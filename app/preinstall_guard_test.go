package app

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	evmtypes "github.com/evmos/ethermint/x/evm/types"
	"github.com/stretchr/testify/suite"

	errorsmod "cosmossdk.io/errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/gov"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
)

const (
	testPreinstallCode    = "0x6001600155"
	testUnprotectedTarget = "0x00000000000000000000000000000000000A11cE"
)

type PreinstallGuardTestSuite struct {
	suite.Suite

	app *App
	ctx sdk.Context
}

func TestPreinstallGuardTestSuite(t *testing.T) {
	suite.Run(t, new(PreinstallGuardTestSuite))
}

func (s *PreinstallGuardTestSuite) SetupTest() {
	s.app = Setup(s.T(), "")
	s.ctx = s.app.NewContext(false)
}

func (s *PreinstallGuardTestSuite) registerMsg(targets ...string) *evmtypes.MsgRegisterPreinstalls {
	msg := &evmtypes.MsgRegisterPreinstalls{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String()}
	for _, target := range targets {
		msg.Preinstalls = append(msg.Preinstalls, evmtypes.Preinstall{Name: "test", Address: target, Code: testPreinstallCode})
	}
	return msg
}

func (s *PreinstallGuardTestSuite) hasCode(target string) bool {
	acct := s.app.EvmKeeper.GetAccount(s.ctx, common.HexToAddress(target))
	return acct != nil && acct.IsContract()
}

func (s *PreinstallGuardTestSuite) TestRegisterPreinstalls() {
	protected := unblockableHexAddresses[0]
	gov := authtypes.NewModuleAddress(govtypes.ModuleName)

	testCases := []struct {
		name         string
		malleate     func() sdk.Msg
		expProtected bool
	}{
		{"unprotected", func() sdk.Msg { return s.registerMsg(testUnprotectedTarget) }, false},
		{"protected", func() sdk.Msg { return s.registerMsg(protected) }, true},
		{"protected, lower case without prefix", func() sdk.Msg {
			return s.registerMsg(strings.ToLower(strings.TrimPrefix(protected, "0x")))
		}, true},
		{"protected after unprotected", func() sdk.Msg {
			return s.registerMsg(testUnprotectedTarget, protected)
		}, true},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			msg := tc.malleate()

			_, err := s.app.GovKeeper.SubmitProposal(s.ctx, []sdk.Msg{msg}, "", "title", "summary", gov, false)
			if tc.expProtected {
				s.Require().ErrorIs(err, evmtypes.ErrInvalidPreinstall)
				codespace, code, _ := errorsmod.ABCIInfo(err, false)
				s.Require().Equal(evmtypes.ErrInvalidPreinstall.Codespace(), codespace)
				s.Require().Equal(evmtypes.ErrInvalidPreinstall.ABCICode(), code)
			} else {
				s.Require().NoError(err)
			}

			_, err = s.app.MsgServiceRouter().Handler(msg)(s.ctx, msg)
			if tc.expProtected {
				s.Require().ErrorIs(err, evmtypes.ErrInvalidPreinstall)
				s.Require().ErrorContains(err, "is protected")
				s.Require().False(s.hasCode(testUnprotectedTarget))
			} else {
				s.Require().NoError(err)
				s.Require().True(s.hasCode(testUnprotectedTarget))
			}
			s.Require().False(s.hasCode(protected))
		})
	}
}

// A proposal stored before the guard was active must still fail when it executes.
func (s *PreinstallGuardTestSuite) TestInFlightProposalFailsAtExecution() {
	protected := unblockableHexAddresses[0]
	proposer := authtypes.NewModuleAddress(govtypes.ModuleName)
	params, err := s.app.GovKeeper.Params.Get(s.ctx)
	s.Require().NoError(err)
	start := s.ctx.BlockTime()
	proposal, err := govv1.NewProposal([]sdk.Msg{s.registerMsg(protected)}, 1, start, start.Add(*params.MaxDepositPeriod), "", "title", "summary", proposer, false)
	s.Require().NoError(err)
	s.Require().NoError(s.app.GovKeeper.SetProposal(s.ctx, proposal))
	s.Require().NoError(s.app.GovKeeper.ActivateVotingPeriod(s.ctx, proposal))

	validators, err := s.app.StakingKeeper.GetAllValidators(s.ctx)
	s.Require().NoError(err)
	s.Require().NotEmpty(validators)
	for _, v := range validators {
		valAddr, err := sdk.ValAddressFromBech32(v.GetOperator())
		s.Require().NoError(err)
		s.Require().NoError(s.app.GovKeeper.AddVote(s.ctx, 1, sdk.AccAddress(valAddr), govv1.NewNonSplitVoteOption(govv1.OptionYes), ""))
	}

	endCtx := s.ctx.WithBlockTime(start.Add(*params.VotingPeriod))
	s.Require().NoError(gov.EndBlocker(endCtx, &s.app.GovKeeper))

	executed, err := s.app.GovKeeper.Proposals.Get(endCtx, 1)
	s.Require().NoError(err)
	s.Require().Equal(govv1.StatusFailed, executed.Status)
	s.Require().Contains(executed.FailedReason, "is protected")
	s.Require().False(s.hasCode(protected))
}
