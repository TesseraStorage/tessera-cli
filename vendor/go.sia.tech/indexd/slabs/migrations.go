package slabs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/contracttypes"
	"go.sia.tech/indexd/hosts"
	"go.uber.org/zap"
	"golang.org/x/crypto/chacha20"
)

const migrationSlabsPerWorker = 10

var recoveryFailedReason = fmt.Sprintf("failed to recover the slab's shards for %d days", int(RecoveryWindow/(24*time.Hour)))

type MigrationState struct {
	Height              uint64                            `json:"height"`
	HealthyContracts    []contracttypes.Contract          `json:"healthyContracts"`
	Hosts               []hosts.Host                      `json:"hosts"`
	MaintenanceSettings contracttypes.MaintenanceSettings `json:"maintenanceSettings"`

	MinHostDistanceKm float64 `json:"minHostDistanceKm"`

	FamilyFilterEnabled bool `json:"familyFilterEnabled"`

	PrimaryHosts map[types.PublicKey]bool `json:"primaryHosts,omitempty"`

	SlabAccount map[SlabID][]int64 `json:"slabAccount,omitempty"`

	AccountFamily map[int64]map[types.PublicKey]bool `json:"accountFamily,omitempty"`

	OwnerLookupFailed bool `json:"ownerLookupFailed,omitempty"`
}

type FamilyDecision struct {
	Applied bool

	HasAccount bool

	AccountIDs []int64

	FamilySize int

	Need, Have  int
	FamilyShort bool
}

type (
	Migrator struct {
		hosts               HostClient
		migrationAccountKey types.PrivateKey
		shardTimeout        time.Duration

		recoveryChunkSize int

		log *zap.Logger
	}

	MigrationBatch struct {
		Slabs      []Slab         `json:"slabs"`
		State      MigrationState `json:"state"`
		NextCursor int64          `json:"nextCursor"`
	}

	MigrationResult struct {
		SlabID   SlabID  `json:"slabID"`
		Migrated []Shard `json:"migrated"`
		Lost     []Shard `json:"lost"`

		Recovered bool `json:"recovered"`

		Success bool `json:"success"`
	}
)

func (m *SlabManager) fetchMigrationState(ctx context.Context, slabIDs []SlabID) (state MigrationState, err error) {
	state.MinHostDistanceKm = m.minHostDistanceKm
	const batchSize = 500
	for offset := 0; ; offset += batchSize {
		batch, err := m.store.Hosts(offset, batchSize,
			hosts.WithBlocked(false),
			hosts.WithActiveContracts(true))
		if err != nil {
			return state, fmt.Errorf("failed to fetch hosts: %w", err)
		}

		state.Hosts = append(state.Hosts, batch...)
		if len(batch) < batchSize {
			break
		}
	}

	state.HealthyContracts, err = m.cm.HealthyContracts()
	if err != nil {
		return state, fmt.Errorf("failed to fetch healthy contracts: %w", err)
	}

	state.MaintenanceSettings, err = m.store.MaintenanceSettings()
	if err != nil {
		return state, fmt.Errorf("failed to fetch maintenance settings: %w", err)
	}

	tip, err := m.store.Tip()
	if err != nil {
		return state, fmt.Errorf("failed to fetch consensus tip: %w", err)
	}
	state.Height = tip.Height

	log := m.log.Named("migrations")
	if m.primaryHosts != nil && len(slabIDs) > 0 {
		state.FamilyFilterEnabled = true

		primary, perr := m.primaryHosts(ctx)
		if perr != nil {
			log.Error("repair-family filter FAILING CLOSED for this batch: failed to fetch primary host set; treating primary set as EMPTY", zap.Error(perr))
			primary = map[types.PublicKey]bool{}
		}

		owners, oerr := m.store.SlabAccounts(slabIDs)
		if oerr != nil {
			log.Error("repair-family filter FAILING CLOSED for this batch: failed to fetch slab owners; every slab treated as family-restricted with an empty family", zap.Error(oerr))
			owners = nil
			state.OwnerLookupFailed = true
		}

		accountIDs := make(map[int64]struct{})
		for _, ids := range owners {
			for _, id := range ids {
				accountIDs[id] = struct{}{}
			}
		}
		ids := make([]int64, 0, len(accountIDs))
		for id := range accountIDs {
			ids = append(ids, id)
		}

		var families map[int64]map[types.PublicKey]bool
		if len(ids) > 0 {
			var ferr error
			families, ferr = m.store.AccountFamilyHosts(ids)
			if ferr != nil {
				log.Error("repair-family filter FAILING CLOSED for this batch: failed to fetch account family hosts; treating family as EMPTY", zap.Error(ferr))
				families = map[int64]map[types.PublicKey]bool{}
			}
		}

		state.PrimaryHosts = primary
		state.SlabAccount = owners
		state.AccountFamily = families
	}
	return state, nil
}

func (m *SlabManager) migrateSlab(ctx context.Context, slabID SlabID, state MigrationState, log *zap.Logger) {
	slab, err := m.store.Slab(slabID)
	if err != nil {
		log.Error("failed to fetch slab", zap.Error(err))
		return
	}
	res, attempted := m.migrator.MigrateSlab(ctx, slab, state)
	if !attempted {

		if err := m.store.ReleaseSlabRepairClaim(slabID); err != nil {
			log.Error("failed to release unrepaired slab claim", zap.Error(err))
		}
		return
	}
	m.applyMigrationResult(res, log)
}

func (m *SlabManager) RepairSlabNow(ctx context.Context, id SlabID) error {
	state, err := m.fetchMigrationState(ctx, []SlabID{id})
	if err != nil {
		return err
	}
	m.migrateSlab(ctx, id, state, m.log.Named("repair").With(zap.Stringer("slab", id)))
	return nil
}

type MigratorOption func(*Migrator)

func WithRecoveryChunkSize(size int) MigratorOption {
	return func(m *Migrator) {
		if size <= 0 {
			panic("recovery chunk size must be positive")
		}
		m.recoveryChunkSize = size
	}
}

func NewMigrator(hosts HostClient, migrationAccount types.PrivateKey, log *zap.Logger, opts ...MigratorOption) *Migrator {
	if log == nil {
		log = zap.NewNop()
	}
	m := &Migrator{
		hosts:               hosts,
		migrationAccountKey: migrationAccount,
		shardTimeout:        2 * time.Minute,
		recoveryChunkSize:   defaultRecoveryChunkSize,
		log:                 log,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

type repairSequenceStamper interface {
	SetSequenceForSlab(SlabID, string)
}

func (m *Migrator) executeMigration(ctx context.Context, slab Slab, targets []migrationTarget, candidates []types.PublicKey, hostCosts map[types.PublicKey]types.Currency, log *zap.Logger) (migrated, lost []Shard, downloadElapsed, uploadElapsed time.Duration, err error) {

	if stamper, ok := m.hosts.(repairSequenceStamper); ok {
		seen := make(map[repairCause]bool, len(targets))
		var causes []string
		for _, t := range targets {
			if !seen[t.Cause] {
				seen[t.Cause] = true
				causes = append(causes, string(t.Cause))
			}
		}
		stamper.SetSequenceForSlab(slab.ID, strings.Join(causes, ","))
	}

	indices := make([]int, len(targets))
	for i, t := range targets {
		indices[i] = t.Index
	}
	required := make([]bool, len(slab.Sectors))
	for _, i := range indices {
		required[i] = true
	}

	downloadStart := time.Now()
	shards, lost, err := m.recoverShards(ctx, slab, required, hostCosts, log.Named("recover"))
	downloadElapsed = time.Since(downloadStart)
	if err != nil {
		return nil, lost, downloadElapsed, 0, err
	}

	nonce := make([]byte, 24)
	for i, req := range required {
		if !req {
			shards[i] = nil
			continue
		}

		nonce[0] = byte(i)
		c, _ := chacha20.NewUnauthenticatedCipher(slab.EncryptionKey[:], nonce)
		c.XORKeyStream(shards[i], shards[i])
	}

	priority := make([]int, len(shards))
	for i := range priority {
		priority[i] = 1
	}
	for _, t := range targets {
		if t.Cause == causeLost || t.Cause == causeBadHost {
			priority[t.Index] = 0
		}
	}
	uploadStart := time.Now()
	migrated, err = m.uploadShards(ctx, slab, shards, candidates, priority, log.Named("migrate"))
	uploadElapsed = time.Since(uploadStart)
	if err != nil {
		log.Warn("failed to upload migrated shards",
			zap.Duration("downloadElapsed", downloadElapsed),
			zap.Duration("uploadElapsed", uploadElapsed),
			zap.Int("migrated", len(migrated)), zap.Error(err))
	}
	return migrated, lost, downloadElapsed, uploadElapsed, nil
}

func (m *SlabManager) applyMigrationResult(res MigrationResult, log *zap.Logger) error {
	var errs []error

	if len(res.Lost) > 0 {
		lostByHost := make(map[types.PublicKey][]types.Hash256)
		for _, s := range res.Lost {
			lostByHost[s.HostKey] = append(lostByHost[s.HostKey], s.Root)
		}
		for hk, roots := range lostByHost {
			if err := m.store.MarkSectorsLost(hk, roots); err != nil {
				log.Error("failed to mark sectors as lost", zap.Stringer("host", hk), zap.Error(err))
				errs = append(errs, fmt.Errorf("failed to mark sectors as lost: %w", err))
			}
		}
	}

	if !res.Recovered {
		if _, err := m.store.RecordFailedSlabRecovery(res.SlabID, recoveryFailedReason); errors.Is(err, ErrSlabNotFound) {
			log.Debug("unrecovered slab no longer exists", zap.Error(err))
		} else if err != nil {
			log.Error("failed to record failed slab recovery", zap.Error(err))
			errs = append(errs, fmt.Errorf("failed to record failed slab recovery: %w", err))
		}
		if err := m.store.MarkSlabRepaired(res.SlabID, false); errors.Is(err, ErrSlabNotFound) {
			log.Debug("unrecovered slab no longer exists", zap.Error(err))
		} else if err != nil {
			log.Error("failed to apply repair backoff", zap.Error(err))
			errs = append(errs, fmt.Errorf("failed to apply repair backoff: %w", err))
		}
		return errors.Join(errs...)
	}

	persisted := 0
	for _, s := range res.Migrated {
		if migrated, err := m.store.MigrateSector(s.Root, s.HostKey); err != nil {
			log.Error("failed to record migrated sector", zap.Stringer("root", s.Root), zap.Error(err))
			errs = append(errs, fmt.Errorf("failed to record migrated sector: %w", err))
			continue
		} else if !migrated {

			log.Warn("migrated sector no longer applicable", zap.Stringer("root", s.Root), zap.Stringer("host", s.HostKey))
			continue
		}
		persisted++
	}
	if persisted > 0 {

		if err := m.store.RecordSlabMigrated(res.SlabID); err != nil {
			log.Debug("failed to record slab migration", zap.Error(err))
		}

		if err := m.store.RefreshFundableSetCeilingFlagForSlab(res.SlabID); err != nil {
			log.Warn("failed to refresh fundable-set ceiling flag after migration", zap.Stringer("slab", res.SlabID), zap.Error(err))
		}
	}

	if !res.Success || persisted != len(res.Migrated) {
		if err := m.store.ReleaseSlabRepairClaim(res.SlabID); err != nil {
			errs = append(errs, fmt.Errorf("failed to release slab repair claim: %w", err))
		}
		return errors.Join(errs...)
	}
	if err := m.store.MarkSlabRepaired(res.SlabID, true); errors.Is(err, ErrSlabNotFound) {

		log.Debug("repaired slab no longer exists", zap.Error(err))
	} else if err != nil {
		log.Error("failed to mark slab repaired", zap.Error(err))
		errs = append(errs, fmt.Errorf("failed to mark slab repaired: %w", err))
	}
	return errors.Join(errs...)
}

func (m *SlabManager) releaseRepairClaims(ids []SlabID, log *zap.Logger) {
	for _, id := range ids {
		if err := m.store.ReleaseSlabRepairClaim(id); err != nil {
			log.Error("failed to release slab repair claim", zap.Stringer("slab", id), zap.Error(err))
		}
	}
}

func (m *SlabManager) PrepareMigrationBatch(ctx context.Context, cursor int64, limit int) (MigrationBatch, error) {
	ids, nextCursor, err := m.store.UnhealthySlabs(cursor, limit)
	if err != nil {
		return MigrationBatch{}, fmt.Errorf("failed to fetch unhealthy slabs: %w", err)
	} else if len(ids) == 0 {
		return MigrationBatch{NextCursor: nextCursor}, nil
	}

	state, err := m.fetchMigrationState(ctx, ids)
	if err != nil {

		m.releaseRepairClaims(ids, m.log.Named("migrations"))
		return MigrationBatch{}, fmt.Errorf("failed to fetch migration state: %w", err)
	}

	log := m.log.Named("migrations")
	batchSlabs := make([]Slab, 0, len(ids))
	for _, id := range ids {
		slab, err := m.store.Slab(id)
		if err != nil {

			log.Error("failed to fetch slab", zap.Stringer("slab", id), zap.Error(err))
			if relErr := m.store.ReleaseSlabRepairClaim(id); relErr != nil {
				log.Error("failed to release slab repair claim", zap.Error(relErr))
			}
			continue
		}
		batchSlabs = append(batchSlabs, slab)
	}

	return MigrationBatch{
		Slabs:      batchSlabs,
		State:      state,
		NextCursor: nextCursor,
	}, nil
}

func (m *SlabManager) ApplyMigrationResults(results []MigrationResult) error {
	log := m.log.Named("migrations")
	failed := 0
	var lastErr error
	for _, res := range results {
		if err := m.applyMigrationResult(res, log.With(zap.Stringer("slab", res.SlabID))); err != nil {
			failed++
			lastErr = err
		}
	}
	if len(results) > 0 && failed == len(results) {
		return fmt.Errorf("failed to persist all %d migration results: %w", len(results), lastErr)
	}
	return nil
}

func hostCostMap(hs []hosts.Host) map[types.PublicKey]types.Currency {
	m := make(map[types.PublicKey]types.Currency, len(hs))
	for _, h := range hs {
		m[h.PublicKey] = h.Settings.Prices.EgressPrice
	}
	return m
}

func (m *Migrator) MigrateSlab(ctx context.Context, slab Slab, state MigrationState) (res MigrationResult, attempted bool) {
	res = MigrationResult{SlabID: slab.ID}

	if ctx.Err() != nil {
		return res, false
	}
	log := m.log.With(zap.Stringer("slab", slab.ID))

	targets, candidates, decision := sectorsToMigrate(slab, state)

	if decision.Applied {
		if !decision.HasAccount {
			log.Info("repair_no_account: slab has no owning account in account_slabs, candidate selection left unrestricted")
		} else if decision.FamilyShort {
			log.Warn("repair_family_short",
				zap.Int64s("account", decision.AccountIDs),
				zap.Int("need", decision.Need),
				zap.Int("have", decision.Have),
				zap.Int("familySize", decision.FamilySize))
		}
	}
	if len(targets) == 0 {
		log.Debug("tried to migrate slab but no indices require migration")
		return res, false
	} else if len(candidates) == 0 {
		log.Warn("tried to migrate slab but no hosts are available for migration")
		return res, false
	}
	indices := make([]int, len(targets))
	for i, t := range targets {
		indices[i] = t.Index
	}
	log = log.With(zap.Int("toMigrate", len(indices)), zap.Int("uploadCandidates", len(candidates)))

	migrated, lost, downloadElapsed, uploadElapsed, err := m.executeMigration(ctx, slab, targets, candidates, hostCostMap(state.Hosts), log)
	res.Migrated, res.Lost = migrated, lost
	log = log.With(zap.Duration("downloadElapsed", downloadElapsed), zap.Duration("uploadElapsed", uploadElapsed), zap.Int("migrated", len(migrated)))
	if err != nil {
		if ctx.Err() == nil {
			log.Error("failed to recover slab", zap.Error(err))
		}
		return res, true
	}
	res.Recovered = true
	res.Success = len(migrated) == len(indices)
	if res.Success {
		log.Debug("slab successfully repaired")
	} else {
		log.Debug("slab partially repaired")
	}
	return res, true
}

type repairCause string

const (
	causeLost        repairCause = "lost"
	causeBadHost     repairCause = "bad_host"
	causeBadContract repairCause = "bad_contract"
)

type migrationTarget struct {
	Index int
	Cause repairCause
}

func sectorsToMigrate(slab Slab, state MigrationState) ([]migrationTarget, []types.PublicKey, FamilyDecision) {

	hostsMap := make(map[types.PublicKey]hosts.Host)
	for _, host := range state.Hosts {
		if host.IsGood() {
			hostsMap[host.PublicKey] = host
		}
	}

	healthyContractMap := make(map[types.FileContractID]contracttypes.Contract)
	hasAppendContract := make(map[types.PublicKey]struct{})
	for _, contract := range state.HealthyContracts {
		host, ok := hostsMap[contract.HostKey]
		if !ok {
			continue
		}
		healthyContractMap[contract.ID] = contract
		if contract.GoodForAppend(host.Settings, state.MaintenanceSettings.RenewWindow, state.Height, state.MaintenanceSettings.Period) == nil {
			hasAppendContract[contract.HostKey] = struct{}{}
		}
	}

	set := hosts.NewSpacedSet(state.MinHostDistanceKm)

	var toMigrate []migrationTarget
	for i, sector := range slab.Sectors {
		if sector.HostKey == nil {

			toMigrate = append(toMigrate, migrationTarget{Index: i, Cause: causeLost})
			continue
		}

		host, ok := hostsMap[*sector.HostKey]
		if !ok {

			toMigrate = append(toMigrate, migrationTarget{Index: i, Cause: causeBadHost})
			continue
		}

		delete(hostsMap, *sector.HostKey)

		if sector.ContractID != nil {
			if _, ok := healthyContractMap[*sector.ContractID]; !ok {

				toMigrate = append(toMigrate, migrationTarget{Index: i, Cause: causeBadContract})
				continue
			}
			delete(healthyContractMap, *sector.ContractID)
		}

		set.Add(host)
	}

	decision := FamilyDecision{Applied: state.FamilyFilterEnabled, Need: len(toMigrate)}
	if state.FamilyFilterEnabled {
		accountIDs := state.SlabAccount[slab.ID]

		decision.HasAccount = len(accountIDs) > 0 || state.OwnerLookupFailed
		decision.AccountIDs = accountIDs
		if decision.HasAccount {
			family := make(map[types.PublicKey]bool)
			for _, acc := range accountIDs {
				for pk := range state.AccountFamily[acc] {
					if state.PrimaryHosts[pk] {
						family[pk] = true
					}
				}
			}
			decision.FamilySize = len(family)
			for pk := range hostsMap {
				if !family[pk] {
					delete(hostsMap, pk)
				}
			}
		}

	}

	var candidates []types.PublicKey
	for _, host := range hostsMap {
		if _, ok := hasAppendContract[host.PublicKey]; !ok {

			continue
		} else if !host.GoodForUpload() {

			continue
		}

		if set.Add(host) {
			candidates = append(candidates, host.PublicKey)
		}
	}
	decision.Have = len(candidates)
	decision.FamilyShort = decision.Applied && decision.HasAccount && decision.Have < decision.Need
	return toMigrate, candidates, decision
}
