package app

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	evmkeeper "github.com/evmos/ethermint/x/evm/keeper"
	evmtypes "github.com/evmos/ethermint/x/evm/types"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
)

// preinstallAddressPolicy refuses preinstalls at an address in the protected list.
func preinstallAddressPolicy(_ sdk.Context, addr common.Address) error {
	if IsProtected(addr.Bytes()) {
		return errorsmod.Wrapf(evmtypes.ErrInvalidPreinstall, "address %s is protected", addr)
	}
	return nil
}

// preinstallGovHooks fails the submission of proposals that preinstall at a protected address.
type preinstallGovHooks struct {
	// nil; only supplies no-op methods for the other hooks.
	govtypes.MultiGovHooks

	getProposal func(ctx context.Context, proposalID uint64) (govv1.Proposal, error)
	policy      evmkeeper.PreinstallAddressPolicy
}

// AfterProposalSubmission implements govtypes.GovHooks.
func (h preinstallGovHooks) AfterProposalSubmission(ctx context.Context, proposalID uint64, _ sdk.AccAddress) error {
	proposal, err := h.getProposal(ctx, proposalID)
	if err != nil {
		return err
	}
	msgs, err := proposal.GetMsgs()
	if err != nil {
		return err
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	for _, msg := range msgs {
		m, ok := msg.(*evmtypes.MsgRegisterPreinstalls)
		if !ok {
			continue
		}
		for _, p := range m.Preinstalls {
			if err := h.policy(sdkCtx, common.HexToAddress(p.Address)); err != nil {
				return err
			}
		}
	}
	return nil
}
