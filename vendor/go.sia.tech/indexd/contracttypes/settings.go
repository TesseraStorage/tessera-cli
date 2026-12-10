package contracttypes

type MaintenanceSettings struct {
	Enabled bool `json:"enabled"`

	Period uint64 `json:"period"`

	RenewWindow uint64 `json:"renewWindow"`

	WantedContracts uint64 `json:"wantedContracts"`
}
