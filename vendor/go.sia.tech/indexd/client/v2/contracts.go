package client

import (
	"context"
	"fmt"
	"time"

	"go.sia.tech/core/consensus"
	proto "go.sia.tech/core/rhp/v4"
	"go.sia.tech/core/types"
	"go.sia.tech/coreutils/rhp/v4"
)

type ChainManager interface {
	TipState() consensus.State

	V2TransactionSet(basis types.ChainIndex, txn types.V2Transaction) (types.ChainIndex, []types.V2Transaction, error)
}

type (
	FormContractParams struct {
		HostKey     types.PublicKey
		HostAddress types.Address
		proto.RPCFormContractParams
	}

	RefreshContractParams struct {
		Contract   rhp.ContractRevision
		Allowance  types.Currency
		Collateral types.Currency
	}

	RenewContractParams struct {
		Contract    rhp.ContractRevision
		Allowance   types.Currency
		Collateral  types.Currency
		ProofHeight uint64
	}
)

func (c *Client) FormContract(ctx context.Context, chain ChainManager, signer rhp.FormContractSigner, params FormContractParams) (result rhp.RPCFormContractResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCFormContractResult{}, err
	}
	defer done()

	err = c.rpcFn(ctx, params.HostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, params.HostKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		result, err = rhp.RPCFormContract(ctx, transport, chain, signer, chain.TipState(), settings.Prices, params.HostKey, params.HostAddress, params.RPCFormContractParams)
		return err
	})
	return
}

func (c *Client) RefreshContract(ctx context.Context, chain ChainManager, signer rhp.FormContractSigner, params RefreshContractParams) (result rhp.RPCRefreshContractResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCRefreshContractResult{}, err
	}
	defer done()

	revision := params.Contract.Revision
	rpcParams := proto.RPCRefreshContractParams{
		ContractID: params.Contract.ID,
		Allowance:  params.Allowance,
		Collateral: params.Collateral,
	}

	err = c.rpcFn(ctx, revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, revision.HostPublicKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		result, err = rhp.RPCRefreshContractPartialRollover(ctx, transport, chain, signer, chain.TipState(), settings.Prices, settings.WalletAddress, revision, rpcParams)
		return err
	})
	return
}

func (c *Client) RenewContract(ctx context.Context, chain ChainManager, signer rhp.FormContractSigner, params RenewContractParams) (result rhp.RPCRenewContractResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCRenewContractResult{}, err
	}
	defer done()

	revision := params.Contract.Revision
	rpcParams := proto.RPCRenewContractParams{
		ContractID:  params.Contract.ID,
		Allowance:   params.Allowance,
		Collateral:  params.Collateral,
		ProofHeight: params.ProofHeight,
	}

	err = c.rpcFn(ctx, revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, revision.HostPublicKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		result, err = rhp.RPCRenewContract(ctx, transport, chain, signer, chain.TipState(), settings.Prices, settings.WalletAddress, revision, rpcParams)
		return err
	})
	return
}

func (c *Client) LatestRevision(ctx context.Context, chain ChainManager, hostKey, renterKey types.PublicKey, contractID types.FileContractID) (resp proto.RPCLatestRevisionResponse, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return proto.RPCLatestRevisionResponse{}, err
	}
	defer done()

	err = c.rpcFn(ctx, hostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		resp, err = rhp.RPCLatestRevision(ctx, transport, chain.TipState(), renterKey, contractID)
		return err
	})
	return
}

func (c *Client) SectorRoots(ctx context.Context, signer rhp.ContractSigner, chain ChainManager, contract rhp.ContractRevision, offset, length uint64) (result rhp.RPCSectorRootsResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCSectorRootsResult{}, err
	}
	defer done()

	err = c.rpcFn(ctx, contract.Revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, contract.Revision.HostPublicKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		result, err = rhp.RPCSectorRoots(ctx, transport, chain.TipState(), settings.Prices, signer, contract, offset, length)
		return err
	})
	return
}

func (c *Client) FreeSectors(ctx context.Context, signer rhp.ContractSigner, chain ChainManager, contract rhp.ContractRevision, indices []uint64) (result rhp.RPCFreeSectorsResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCFreeSectorsResult{}, err
	}
	defer done()

	err = c.rpcFn(ctx, contract.Revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		settings, _, err := c.settings(ctx, contract.Revision.HostPublicKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		result, err = rhp.RPCFreeSectors(ctx, transport, signer, chain.TipState(), settings.Prices, contract, indices)
		return err
	})
	return
}

func (c *Client) AppendSectors(ctx context.Context, signer rhp.ContractSigner, chain ChainManager, revision rhp.ContractRevision, sectors []types.Hash256) (res rhp.RPCAppendSectorsResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCAppendSectorsResult{}, err
	}
	defer done()

	err = c.rpcFn(ctx, revision.Revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		hostKey := revision.Revision.HostPublicKey
		settings, _, err := c.settings(ctx, hostKey, transport)
		if err != nil {
			return fmt.Errorf("failed to get host prices: %w", err)
		}
		tipState := chain.TipState()
		if c.checkPricesHeight(settings.Prices, tipState.Index.Height) != nil {
			settings, err = c.refreshSettings(ctx, hostKey, transport)
			if err != nil {
				return fmt.Errorf("failed to refresh host prices: %w", err)
			}
		}
		if err := c.checkPricesHeight(settings.Prices, tipState.Index.Height); err != nil {
			return err
		}
		res, err = rhp.RPCAppendSectors(ctx, transport, signer, tipState, settings.Prices, revision, sectors)
		return err
	})
	return
}

func (c *Client) ReplenishAccounts(ctx context.Context, signer rhp.ContractSigner, chain ChainManager, params rhp.RPCReplenishAccountsParams) (result rhp.RPCReplenishAccountsResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCReplenishAccountsResult{}, err
	}
	defer done()

	err = c.rpcFn(ctx, params.Contract.Revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		result, err = rhp.RPCReplenishAccounts(ctx, transport, params, chain.TipState(), signer)
		return err
	})
	return
}

func (c *Client) AttachPools(ctx context.Context, hostKey types.PublicKey, inputs []rhp.PoolAttachInput, validity time.Duration) error {
	done, err := c.tg.Add()
	if err != nil {
		return err
	}
	defer done()

	return c.rpcFn(ctx, hostKey, func(ctx context.Context, transport rhp.TransportClient) error {
		return rhp.RPCAttachPools(ctx, transport, inputs, validity)
	})
}

func (c *Client) ReplenishPools(ctx context.Context, signer rhp.ContractSigner, chain ChainManager, params rhp.RPCReplenishPoolsParams) (result rhp.RPCReplenishPoolsResult, err error) {
	done, err := c.tg.Add()
	if err != nil {
		return rhp.RPCReplenishPoolsResult{}, err
	}
	defer done()

	err = c.rpcFn(ctx, params.Contract.Revision.HostPublicKey, func(ctx context.Context, transport rhp.TransportClient) error {
		result, err = rhp.RPCReplenishPools(ctx, transport, params, chain.TipState(), signer)
		return err
	})
	return
}
