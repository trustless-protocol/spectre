package chain

import (
	"context"
	"fmt"
	"time"

	contractICS20Transfer "relayer/bindings/ICS20Transfer"
	contractICS26Router "relayer/bindings/ICS26Router"
	spectreContract "relayer/bindings/SpectreClient"
	relayerclient "relayer/client"
	"relayer/services"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

// TransferPort is the ICS20 port the router maps to ICS20Transfer.
const TransferPort = "transfer"

// Contracts are the ETH contracts the checks read. The first three come from
// the relayer config; the rest are read from the router every round, so a
// replaced app, access manager or escrow is picked up.
type Contracts struct {
	Router            common.Address
	Spectre           common.Address
	SignatureVerifier common.Address // zero when the config names none

	AccessManager  common.Address // router.authority()
	ICS20          common.Address // router.getIBCApp("transfer")
	Escrow         common.Address // ics20.getEscrow(ics26_client_id); zero before one exists
	EscrowBeacon   common.Address
	IBCERC20Beacon common.Address
}

// Contracts resolves the contract addresses once per round.
func (e *Env) Contracts(ctx context.Context) (Contracts, error) {
	return e.contracts.get(e.Round(), func() (Contracts, error) { return e.resolveContracts(ctx) })
}

func (e *Env) resolveContracts(ctx context.Context) (Contracts, error) {
	c := Contracts{
		Router:            e.Cfg.ICS26Address,
		Spectre:           e.Cfg.SpectreClient,
		SignatureVerifier: e.Cfg.SignatureVerifier,
	}
	router, err := contractICS26Router.NewContractICS26RouterCaller(c.Router, e.ETH)
	if err != nil {
		return c, fmt.Errorf("bind router: %w", err)
	}
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	opts := &bind.CallOpts{Context: cctx}
	if c.AccessManager, err = router.Authority(opts); err != nil {
		return c, fmt.Errorf("router authority(): %w", err)
	}
	if c.ICS20, err = router.GetIBCApp(opts, TransferPort); err != nil {
		return c, fmt.Errorf("router getIBCApp(%q): %w", TransferPort, err)
	}
	ics20, err := contractICS20Transfer.NewContractICS20TransferCaller(c.ICS20, e.ETH)
	if err != nil {
		return c, fmt.Errorf("bind ics20: %w", err)
	}
	if c.Escrow, err = ics20.GetEscrow(opts, e.Cfg.ICS26ClientID); err != nil {
		return c, fmt.Errorf("ics20 getEscrow(%q): %w", e.Cfg.ICS26ClientID, err)
	}
	if c.EscrowBeacon, err = ics20.GetEscrowBeacon(opts); err != nil {
		return c, fmt.Errorf("ics20 getEscrowBeacon(): %w", err)
	}
	if c.IBCERC20Beacon, err = ics20.GetIBCERC20Beacon(opts); err != nil {
		return c, fmt.Errorf("ics20 getIBCERC20Beacon(): %w", err)
	}
	return c, nil
}

// SpectreState is the SpectreClient on ETH.
type SpectreState struct {
	ClientState relayerclient.ClientState
	// PinnedTime is the consensus time of the pinned validator-set snapshot, the
	// anchor the contract measures expiry from. HasPinned is false for a client
	// deployed before getPinnedSnapshot existed (#541).
	PinnedHeight uint64
	PinnedTime   time.Time
	HasPinned    bool
}

// Spectre reads the SpectreClient once per round.
func (e *Env) Spectre(ctx context.Context) (SpectreState, error) {
	return e.spectre.get(e.Round(), func() (SpectreState, error) { return e.readSpectre(ctx) })
}

func (e *Env) readSpectre(ctx context.Context) (SpectreState, error) {
	var s SpectreState
	client, err := spectreContract.NewContractSpectreClientCaller(e.Cfg.SpectreClient, e.ETH)
	if err != nil {
		return s, fmt.Errorf("bind spectre client: %w", err)
	}
	cctx, cancel := e.Ctx(ctx)
	defer cancel()
	raw, err := client.GetClientState(&bind.CallOpts{Context: cctx})
	if err != nil {
		return s, fmt.Errorf("spectre getClientState(): %w", err)
	}
	if s.ClientState, err = relayerclient.DecodeClientState(raw); err != nil {
		return s, fmt.Errorf("decode spectre client state: %w", err)
	}
	snap, err := client.GetPinnedSnapshot(&bind.CallOpts{Context: cctx})
	switch {
	case err == nil:
		if snap.Timestamp == nil || snap.Timestamp.Sign() <= 0 || !snap.Timestamp.IsInt64() {
			return s, fmt.Errorf("spectre getPinnedSnapshot(): bad timestamp %v", snap.Timestamp)
		}
		s.PinnedHeight = snap.Height
		s.PinnedTime = time.Unix(0, snap.Timestamp.Int64()).UTC()
		s.HasPinned = true
	case services.IsEVMRevert(err):
		// Pre-#541 deployment: no getter. The expiry check falls back to the
		// latest height's header time, as the relayer does.
	default:
		return s, fmt.Errorf("spectre getPinnedSnapshot(): %w", err)
	}
	return s, nil
}
