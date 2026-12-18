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

type PreinstallPolicyTestSuite struct {
	suite.Suite

	app *App
	ctx sdk.Context
}

func TestPreinstallPolicyTestSuite(t *testing.T) {
	suite.Run(t, new(PreinstallPolicyTestSuite))
}

func (s *PreinstallPolicyTestSuite) SetupTest() {
	s.app = Setup(s.T(), "")
	s.ctx = s.app.NewContext(false)
}

func (s *PreinstallPolicyTestSuite) registerMsg(targets ...string) *evmtypes.MsgRegisterPreinstalls {
	msg := &evmtypes.MsgRegisterPreinstalls{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String()}
	for _, target := range targets {
		msg.Preinstalls = append(msg.Preinstalls, evmtypes.Preinstall{Name: "test", Address: target, Code: testPreinstallCode})
	}
	return msg
}

func (s *PreinstallPolicyTestSuite) hasCode(target string) bool {
	acct := s.app.EvmKeeper.GetAccount(s.ctx, common.HexToAddress(target))
	return acct != nil && acct.IsContract()
}

func (s *PreinstallPolicyTestSuite) SetupSubTest() {
	s.SetupTest()
}

func (s *PreinstallPolicyTestSuite) TestRegisterPreinstalls() {
	protected := protectedHexAddresses[0]
	gov := authtypes.NewModuleAddress(govtypes.ModuleName)

	testCases := []struct {
		name         string
		malleate     func() *evmtypes.MsgRegisterPreinstalls
		expSubmitErr error
		expExecErr   error
	}{
		{"unprotected", func() *evmtypes.MsgRegisterPreinstalls { return s.registerMsg(testUnprotectedTarget) }, nil, nil},
		{
			"protected", func() *evmtypes.MsgRegisterPreinstalls { return s.registerMsg(protected) },
			evmtypes.ErrInvalidPreinstall, evmtypes.ErrInvalidPreinstall,
		},
		{"protected, lower case without prefix", func() *evmtypes.MsgRegisterPreinstalls {
			return s.registerMsg(strings.ToLower(strings.TrimPrefix(protected, "0x")))
		}, evmtypes.ErrInvalidPreinstall, evmtypes.ErrInvalidPreinstall},
		{"protected after unprotected", func() *evmtypes.MsgRegisterPreinstalls {
			return s.registerMsg(testUnprotectedTarget, protected)
		}, evmtypes.ErrInvalidPreinstall, evmtypes.ErrInvalidPreinstall},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			msg := tc.malleate()

			_, err := s.app.GovKeeper.SubmitProposal(s.ctx, []sdk.Msg{msg}, "", "title", "summary", gov, false)
			if tc.expSubmitErr != nil {
				s.Require().ErrorIs(err, tc.expSubmitErr)
				codespace, code, _ := errorsmod.ABCIInfo(err, false)
				s.Require().Equal(evmtypes.ErrInvalidPreinstall.Codespace(), codespace)
				s.Require().Equal(evmtypes.ErrInvalidPreinstall.ABCICode(), code)
			} else {
				s.Require().NoError(err)
			}

			// BaseApp and gov execution drop a failed message's writes; the cache context does the same here.
			cacheCtx, write := s.ctx.CacheContext()
			_, err = s.app.MsgServiceRouter().Handler(msg)(cacheCtx, msg)
			if err == nil {
				write()
			}
			if tc.expExecErr != nil {
				s.Require().ErrorIs(err, tc.expExecErr)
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

// Genesis calls AddPreinstalls without going through the msg server.
func (s *PreinstallPolicyTestSuite) TestAddPreinstallsRefusesProtected() {
	protected := protectedHexAddresses[0]
	err := s.app.EvmKeeper.AddPreinstalls(s.ctx, s.registerMsg(protected).Preinstalls)
	s.Require().ErrorIs(err, evmtypes.ErrInvalidPreinstall)
	s.Require().ErrorContains(err, "is protected")
	s.Require().False(s.hasCode(protected))
}

// A proposal stored before the policy was active must still fail when it executes.
func (s *PreinstallPolicyTestSuite) TestInFlightProposalFailsAtExecution() {
	protected := protectedHexAddresses[0]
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
