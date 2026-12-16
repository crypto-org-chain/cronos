package app

import (
	"context"

	gogogrpc "github.com/cosmos/gogoproto/grpc"
	"github.com/ethereum/go-ethereum/common"
	"github.com/evmos/ethermint/x/evm"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
	"google.golang.org/grpc"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
)

// validatePreinstallTargets rejects preinstalls that target an address in the unblockable list.
func validatePreinstallTargets(preinstalls []evmtypes.Preinstall) error {
	for _, p := range preinstalls {
		if IsUnblockable(common.HexToAddress(p.Address).Bytes()) {
			return errorsmod.Wrapf(evmtypes.ErrInvalidPreinstall,
				"preinstall %s, address %s is protected", p.Name, p.Address)
		}
	}
	return nil
}

// guardedEvmModule registers the evm msg server behind preinstallGuardMsgServer.
type guardedEvmModule struct {
	evm.AppModule
}

// RegisterServices implements module.HasServices.
func (m guardedEvmModule) RegisterServices(cfg module.Configurator) {
	m.AppModule.RegisterServices(preinstallGuardConfigurator{cfg})
}

type preinstallGuardConfigurator struct {
	module.Configurator
}

func (c preinstallGuardConfigurator) MsgServer() gogogrpc.Server {
	return preinstallGuardRegistrar{c.Configurator.MsgServer()}
}

type preinstallGuardRegistrar struct {
	gogogrpc.Server
}

func (r preinstallGuardRegistrar) RegisterService(sd *grpc.ServiceDesc, handler interface{}) {
	if srv, ok := handler.(evmtypes.MsgServer); ok {
		handler = preinstallGuardMsgServer{srv}
	}
	r.Server.RegisterService(sd, handler)
}

type preinstallGuardMsgServer struct {
	evmtypes.MsgServer
}

func (s preinstallGuardMsgServer) RegisterPreinstalls(
	ctx context.Context, req *evmtypes.MsgRegisterPreinstalls,
) (*evmtypes.MsgRegisterPreinstallsResponse, error) {
	if err := validatePreinstallTargets(req.Preinstalls); err != nil {
		return nil, err
	}
	return s.MsgServer.RegisterPreinstalls(ctx, req)
}

// preinstallGovHooks fails the submission of proposals that preinstall at a protected address.
type preinstallGovHooks struct {
	govtypes.MultiGovHooks

	getProposal func(ctx context.Context, proposalID uint64) (govv1.Proposal, error)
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
	for _, msg := range msgs {
		if m, ok := msg.(*evmtypes.MsgRegisterPreinstalls); ok {
			if err := validatePreinstallTargets(m.Preinstalls); err != nil {
				return err
			}
		}
	}
	return nil
}
