package chain

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	contractICS26Router "relayer/bindings/ICS26Router"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Packet directions.
const (
	CosmosToEth = "cosmos->eth"
	EthToCosmos = "eth->cosmos"
)

// historyBlocksPerRound bounds one round's history scan (router SendPacket and
// ICS20 IBCERC20ContractCreated logs since router_deploy_block).
const historyBlocksPerRound = 500_000

// Packet is a sent packet whose commitment is still on its source chain: not
// yet acknowledged or timed out.
type Packet struct {
	Direction    string
	Sequence     uint64
	SourceClient string
	DestClient   string
	// SentAt is the source block time. When SentAtKnown is false the send event
	// could not be found and SentAt is when the bot first saw the packet.
	SentAt      time.Time
	SentAtKnown bool
	Timeout     time.Time // zero when unknown
	Received    bool      // the destination holds a receipt
}

// Stage says where the packet is stuck.
func (p Packet) Stage() string {
	if p.Received {
		return "received on the destination, ack not back on the source"
	}
	return "not received on the destination"
}

// packetInfo is what the tracker keeps per open packet.
type packetInfo struct {
	SentAt      time.Time `json:"sent_at"`
	SentAtKnown bool      `json:"sent_at_known"`
	Timeout     uint64    `json:"timeout"` // unix seconds; 0 = unknown
	DestClient  string    `json:"dest_client"`
}

type packetState struct {
	EthNext    uint64                `json:"eth_next"`
	EthOpen    map[uint64]packetInfo `json:"eth_open"`
	CosmosOpen map[uint64]packetInfo `json:"cosmos_open"`
}

const packetStoreKey = "_packets"

// OpenPackets lists the packets of this relay path whose commitment is still
// on the source chain, both directions, once per round.
func (e *Env) OpenPackets(ctx context.Context) ([]Packet, error) {
	return e.packets.get(e.Round(), func() ([]Packet, error) { return e.trackPackets(ctx) })
}

func (e *Env) trackPackets(ctx context.Context) ([]Packet, error) {
	e.packetMu.Lock()
	defer e.packetMu.Unlock()

	var st packetState
	if _, err := e.Store.Load(packetStoreKey, &st); err != nil {
		return nil, err
	}
	if st.EthOpen == nil {
		st.EthOpen = map[uint64]packetInfo{}
	}
	if st.CosmosOpen == nil {
		st.CosmosOpen = map[uint64]packetInfo{}
	}

	ethPackets, err := e.trackEthPackets(ctx, &st)
	if err != nil {
		return nil, err
	}
	cosmosPackets, err := e.trackCosmosPackets(ctx, &st)
	if err != nil {
		return nil, err
	}
	if err := e.Store.Save(packetStoreKey, st); err != nil {
		return nil, err
	}
	packets := append(cosmosPackets, ethPackets...)
	sort.Slice(packets, func(i, j int) bool {
		if packets[i].Direction != packets[j].Direction {
			return packets[i].Direction < packets[j].Direction
		}
		return packets[i].Sequence < packets[j].Sequence
	})
	return packets, nil
}

// trackEthPackets follows ETH -> Cosmos packets: router SendPacket logs for
// ics26_client_id since router_deploy_block, kept until the router deletes
// the commitment.
func (e *Env) trackEthPackets(ctx context.Context, st *packetState) ([]Packet, error) {
	filterer, err := contractICS26Router.NewContractICS26RouterFilterer(e.Cfg.ICS26Address, e.ETH)
	if err != nil {
		return nil, fmt.Errorf("bind router: %w", err)
	}
	routerABI, err := contractICS26Router.ContractICS26RouterMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("router abi: %w", err)
	}
	q := ethereum.FilterQuery{
		Addresses: []common.Address{e.Cfg.ICS26Address},
		Topics:    [][]common.Hash{{routerABI.Events["SendPacket"].ID}, {TopicString(e.Cfg.ICS26ClientID)}},
	}
	var logs []types.Log
	var next uint64
	if e.Cfg.RouterDeployBlock == 0 {
		// No deploy block: history cannot be bounded, so only new sends are seen.
		logs, next, err = e.ScanLogs(ctx, st.EthNext, q, historyBlocksPerRound)
	} else {
		logs, next, err = e.ScanLogsFrom(ctx, st.EthNext, e.Cfg.RouterDeployBlock, q, historyBlocksPerRound)
	}
	if err != nil {
		return nil, fmt.Errorf("scan SendPacket: %w", err)
	}
	if err := e.addEthSends(ctx, filterer, logs, st); err != nil {
		return nil, err
	}
	st.EthNext = next

	var open []Packet
	for seq, info := range st.EthOpen {
		commitment, err := e.RouterCommitment(ctx, CommitmentKey(e.Cfg.ICS26ClientID, PacketCommitment, seq))
		if err != nil {
			return nil, err
		}
		if commitment == ([32]byte{}) {
			delete(st.EthOpen, seq)
			continue
		}
		received, err := e.PacketReceived(ctx, info.DestClient, seq)
		if err != nil {
			return nil, err
		}
		open = append(open, info.packet(EthToCosmos, seq, e.Cfg.ICS26ClientID, received))
	}
	return open, nil
}

// addEthSends records the SendPacket logs whose commitment is still on the
// router; a packet already settled is not worth a header fetch.
func (e *Env) addEthSends(ctx context.Context, filterer *contractICS26Router.ContractICS26RouterFilterer, logs []types.Log, st *packetState) error {
	for _, l := range logs {
		ev, err := filterer.ParseSendPacket(l)
		if err != nil {
			return fmt.Errorf("parse SendPacket in tx %s: %w", l.TxHash.Hex(), err)
		}
		seq := ev.Packet.Sequence
		if _, known := st.EthOpen[seq]; known {
			continue
		}
		commitment, err := e.RouterCommitment(ctx, CommitmentKey(e.Cfg.ICS26ClientID, PacketCommitment, seq))
		if err != nil {
			return err
		}
		if commitment == ([32]byte{}) {
			continue
		}
		sentAt, err := e.BlockTime(ctx, l.BlockNumber)
		if err != nil {
			return err
		}
		st.EthOpen[seq] = packetInfo{
			SentAt:      sentAt,
			SentAtKnown: true,
			Timeout:     ev.Packet.TimeoutTimestamp,
			DestClient:  ev.Packet.DestClient,
		}
	}
	return nil
}

// trackCosmosPackets follows Cosmos -> ETH packets: the commitments Cosmos
// still holds for cosmos_wasm_client_id.
func (e *Env) trackCosmosPackets(ctx context.Context, st *packetState) ([]Packet, error) {
	seqs, err := e.PacketCommitments(ctx, e.Cfg.CosmosWasmClientID)
	if err != nil {
		return nil, err
	}
	present := make(map[uint64]bool, len(seqs))
	var open []Packet
	now := e.Now().UTC()
	for _, seq := range seqs {
		present[seq] = true
		info, known := st.CosmosOpen[seq]
		if needsSendLookup(info, known, now) {
			found, err := e.cosmosSend(ctx, seq)
			if err != nil {
				return nil, err
			}
			info = mergeSend(info, known, found)
			st.CosmosOpen[seq] = info
		}
		receipt, err := e.RouterCommitment(ctx, CommitmentKey(info.DestClient, PacketReceipt, seq))
		if err != nil {
			return nil, err
		}
		open = append(open, info.packet(CosmosToEth, seq, e.Cfg.CosmosWasmClientID, receipt != [32]byte{}))
	}
	for seq := range st.CosmosOpen {
		if !present[seq] {
			delete(st.CosmosOpen, seq)
		}
	}
	return open, nil
}

// sendLookupWindow: how long after first seeing a Cosmos packet the bot looks
// again for its send_packet event. The commitment query reads committed state,
// the tx index catches up a little later, so a packet seen in between is not
// found at first. Without its timeout packet_timeout_unrefunded can never fire
// for it. Past the window the index is taken as pruned.
const sendLookupWindow = time.Hour

// needsSendLookup: a packet not seen before, or one whose send event was not
// found yet and that was first seen within sendLookupWindow.
func needsSendLookup(info packetInfo, known bool, now time.Time) bool {
	return !known || (!info.SentAtKnown && now.Sub(info.SentAt) < sendLookupWindow)
}

// mergeSend keeps the first-seen time while the send event stays unfound, so a
// retry does not make the packet look younger.
func mergeSend(old packetInfo, known bool, found packetInfo) packetInfo {
	if known && !found.SentAtKnown {
		return old
	}
	return found
}

// cosmosSend finds a Cosmos packet's send_packet event for its time, timeout
// and destination. A pruned tx index leaves only the first-seen time.
func (e *Env) cosmosSend(ctx context.Context, seq uint64) (packetInfo, error) {
	info := packetInfo{SentAt: e.Now().UTC(), DestClient: e.Cfg.ICS26ClientID}
	q := fmt.Sprintf("send_packet.packet_source_client='%s' AND send_packet.packet_sequence='%d'", e.Cfg.CosmosWasmClientID, seq)
	txs, err := e.TxSearch(ctx, q)
	if err != nil {
		return info, err
	}
	if len(txs) == 0 {
		return info, nil
	}
	tx := txs[0]
	sentAt, err := e.CosmosBlockTime(ctx, tx.Height)
	if err != nil {
		return info, err
	}
	info.SentAt, info.SentAtKnown = sentAt, true
	if v, ok := EventAttr(tx, "send_packet", "packet_timeout_timestamp"); ok {
		if t, err := strconv.ParseUint(v, 10, 64); err == nil {
			info.Timeout = t
		}
	}
	if v, ok := EventAttr(tx, "send_packet", "packet_dest_client"); ok && v != "" {
		info.DestClient = v
	}
	return info, nil
}

func (i packetInfo) packet(direction string, seq uint64, source string, received bool) Packet {
	p := Packet{
		Direction:    direction,
		Sequence:     seq,
		SourceClient: source,
		DestClient:   i.DestClient,
		SentAt:       i.SentAt,
		SentAtKnown:  i.SentAtKnown,
		Received:     received,
	}
	if i.Timeout != 0 {
		p.Timeout = time.Unix(int64(i.Timeout), 0).UTC()
	}
	return p
}
