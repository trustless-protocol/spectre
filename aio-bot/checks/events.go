package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"

	"aio-bot/chain"

	contractICS20Transfer "relayer/bindings/ICS20Transfer"
	contractICS26Router "relayer/bindings/ICS26Router"
	spectreContract "relayer/bindings/SpectreClient"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// eventBlocksPerRound bounds one round's log scan for the event checks.
const eventBlocksPerRound = 5_000

func init() {
	Register("misbehaviour", func() Check {
		return &misbehaviour{base: base{name: "misbehaviour", defaults: `{}`}}
	})
	Register("client_migration", func() Check {
		return &clientMigration{base: base{name: "client_migration", defaults: `{}`}}
	})
	Register("admin_events", func() Check {
		return &adminEvents{base: base{name: "admin_events", defaults: `{}`}}
	})
	Register("duplicate_update", func() Check {
		return &duplicateUpdate{base: base{name: "duplicate_update", defaults: `{"window_blocks":2}`}}
	})
}

// eventCursor is what an event check persists: where its ETH and Cosmos
// scans continue. Each event check keeps its own, so one failing check does
// not make another miss events.
type eventCursor struct {
	EthNext    uint64 `json:"eth_next"`
	CosmosNext int64  `json:"cosmos_next"`
}

func logKey(l types.Log) string {
	return fmt.Sprintf("eth/%s/%d", l.TxHash.Hex(), l.Index)
}

// routerEvents is the router ABI, for decoding event data.
var routerEvents = func() *abi.ABI {
	parsed, err := contractICS26Router.ContractICS26RouterMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	return parsed
}()

var routerABI = func() *routerMeta {
	parsed, err := contractICS26Router.ContractICS26RouterMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	return &routerMeta{
		misbehaviourSubmitted: parsed.Events["ICS02MisbehaviourSubmitted"].ID,
		migrationProposed:     parsed.Events["ICS02ClientMigrationProposed"].ID,
		migrated:              parsed.Events["ICS02ClientMigrated"].ID,
		migrationCancelled:    parsed.Events["ICS02ClientMigrationCancelled"].ID,
	}
}()

type routerMeta struct {
	misbehaviourSubmitted, migrationProposed, migrated, migrationCancelled common.Hash
}

func routerFilterer(env *chain.Env) (*contractICS26Router.ContractICS26RouterFilterer, error) {
	f, err := contractICS26Router.NewContractICS26RouterFilterer(env.Cfg.ICS26Address, env.ETH)
	if err != nil {
		return nil, fmt.Errorf("bind router: %w", err)
	}
	return f, nil
}

// misbehaviour: a light client of this path was frozen or sent misbehaviour.
type misbehaviour struct {
	base
	p struct{}
}

func (c *misbehaviour) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *misbehaviour) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *misbehaviour) Run(ctx context.Context) []Finding {
	c.begin()
	var cur eventCursor
	if err := c.load(&cur); err != nil {
		return c.fail(err)
	}
	filterer, err := routerFilterer(c.env)
	if err != nil {
		return c.fail(err)
	}
	q := ethereum.FilterQuery{
		Addresses: []common.Address{c.env.Cfg.SpectreClient, c.env.Cfg.ICS26Address},
		Topics:    [][]common.Hash{{chain.TopicClientFrozen, routerABI.misbehaviourSubmitted}},
	}
	logs, ethNext, err := c.env.ScanLogs(ctx, cur.EthNext, q, eventBlocksPerRound)
	if err != nil {
		return c.fail(err)
	}
	var out []Finding
	for _, l := range logs {
		switch {
		case l.Address == c.env.Cfg.SpectreClient && l.Topics[0] == chain.TopicClientFrozen:
			out = append(out, Finding{Key: logKey(l), Severity: CRIT, Once: true, Message: fmt.Sprintf(
				"SpectreClient %s FROZEN (ClientFrozen) in block %d, tx %s", l.Address.Hex(), l.BlockNumber, l.TxHash.Hex())})
		case l.Address == c.env.Cfg.ICS26Address && l.Topics[0] == routerABI.misbehaviourSubmitted:
			ev, err := filterer.ParseICS02MisbehaviourSubmitted(l)
			if err != nil {
				return c.fail(fmt.Errorf("parse ICS02MisbehaviourSubmitted: %w", err))
			}
			if ev.ClientId != c.env.Cfg.ICS26ClientID {
				continue
			}
			out = append(out, Finding{Key: logKey(l), Severity: CRIT, Once: true, Message: fmt.Sprintf(
				"misbehaviour submitted for router client %s in block %d, tx %s", ev.ClientId, l.BlockNumber, l.TxHash.Hex())})
		}
	}

	from, to, cosmosNext, ok, err := c.env.CosmosRange(ctx, cur.CosmosNext)
	if err != nil {
		return c.fail(err)
	}
	if ok {
		q := fmt.Sprintf("client_misbehaviour.client_id='%s' AND tx.height>=%d AND tx.height<=%d", c.env.Cfg.CosmosWasmClientID, from, to)
		txs, err := c.env.TxSearch(ctx, q)
		if err != nil {
			return c.fail(err)
		}
		for _, tx := range txs {
			out = append(out, Finding{Key: "cosmos/" + tx.Hash.String(), Severity: CRIT, Once: true, Message: fmt.Sprintf(
				"misbehaviour on Cosmos for ETH client %s at height %d, tx %s: the client is frozen", c.env.Cfg.CosmosWasmClientID, tx.Height, tx.Hash)})
		}
	}

	if err := c.save(eventCursor{EthNext: ethNext, CosmosNext: cosmosNext}); err != nil {
		return c.fail(err)
	}
	return out
}

// clientMigration: a governed migration of ics26_client_id was proposed,
// executed or cancelled. After an executed one the relayer config's
// spectre_client must change.
type clientMigration struct {
	base
	p struct{}
}

func (c *clientMigration) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *clientMigration) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

func (c *clientMigration) Run(ctx context.Context) []Finding {
	c.begin()
	var cur eventCursor
	if err := c.load(&cur); err != nil {
		return c.fail(err)
	}
	filterer, err := routerFilterer(c.env)
	if err != nil {
		return c.fail(err)
	}
	q := ethereum.FilterQuery{
		Addresses: []common.Address{c.env.Cfg.ICS26Address},
		Topics:    [][]common.Hash{{routerABI.migrationProposed, routerABI.migrated, routerABI.migrationCancelled}},
	}
	logs, next, err := c.env.ScanLogs(ctx, cur.EthNext, q, eventBlocksPerRound)
	if err != nil {
		return c.fail(err)
	}
	client := c.env.Cfg.ICS26ClientID
	clientTopic := chain.TopicString(client)
	var out []Finding
	for _, l := range logs {
		var msg string
		switch l.Topics[0] {
		case routerABI.migrationProposed:
			if len(l.Topics) < 2 || l.Topics[1] != clientTopic {
				continue
			}
			ev, err := filterer.ParseICS02ClientMigrationProposed(l)
			if err != nil {
				return c.fail(fmt.Errorf("parse ICS02ClientMigrationProposed: %w", err))
			}
			msg = fmt.Sprintf("client migration PROPOSED for %s by %s: executable after %s, expires %s (tx %s)",
				client, ev.Proposer.Hex(), utc(unixTime(ev.ExecuteAfter.Uint64())), utc(unixTime(ev.ExpireAfter.Uint64())), l.TxHash.Hex())
		case routerABI.migrated:
			ev, err := filterer.ParseICS02ClientMigrated(l)
			if err != nil {
				return c.fail(fmt.Errorf("parse ICS02ClientMigrated: %w", err))
			}
			if ev.ClientId != client {
				continue
			}
			msg = fmt.Sprintf("client %s MIGRATED to %s (tx %s): set spectre_client in the relayer config", client, ev.Client.Hex(), l.TxHash.Hex())
		case routerABI.migrationCancelled:
			if len(l.Topics) < 2 || l.Topics[1] != clientTopic {
				continue
			}
			msg = fmt.Sprintf("client migration for %s cancelled (tx %s)", client, l.TxHash.Hex())
		default:
			continue
		}
		out = append(out, Finding{Key: logKey(l), Severity: WARN, Once: true, Message: msg})
	}
	if err := c.save(eventCursor{EthNext: next}); err != nil {
		return c.fail(err)
	}
	return out
}

// adminEvents: a change of rights or code on the contracts of this path.
type adminEvents struct {
	base
	p struct{}
}

func (c *adminEvents) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	return DecodeParams(c, params, &c.p)
}

func (c *adminEvents) Needs() []chain.Endpoint { return []chain.Endpoint{chain.EthRPC} }

// adminTopics are the events read on the contracts other than the
// AccessManager (whose every event is read).
var adminTopics = map[common.Hash]string{
	chain.TopicUpgraded:         "Upgraded",
	chain.TopicAuthorityUpdated: "AuthorityUpdated",
	chain.TopicIBCAppAdded:      "IBCAppAdded",
	chain.TopicRoleGranted:      "RoleGranted",
	chain.TopicRoleRevoked:      "RoleRevoked",
	chain.TopicRoleAdminChanged: "RoleAdminChanged",
	chain.TopicBucketSet:        "BucketSet",
}

func (c *adminEvents) Run(ctx context.Context) []Finding {
	c.begin()
	var cur eventCursor
	if err := c.load(&cur); err != nil {
		return c.fail(err)
	}
	contracts, err := c.env.Contracts(ctx)
	if err != nil {
		return c.fail(err)
	}
	names := map[common.Address]string{}
	add := func(addr common.Address, name string) {
		if addr != (common.Address{}) {
			names[addr] = name
		}
	}
	add(contracts.Router, "router")
	add(contracts.ICS20, "ICS20Transfer")
	add(contracts.EscrowBeacon, "escrow beacon")
	add(contracts.IBCERC20Beacon, "IBCERC20 beacon")
	add(contracts.Spectre, "SpectreClient")
	add(contracts.SignatureVerifier, "SignatureVerifier")
	watched := make([]common.Address, 0, len(names))
	for addr := range names {
		watched = append(watched, addr)
	}
	topics := make([]common.Hash, 0, len(adminTopics))
	for t := range adminTopics {
		topics = append(topics, t)
	}

	from, to, next, ok, err := c.env.EthRange(ctx, cur.EthNext, eventBlocksPerRound)
	if err != nil {
		return c.fail(err)
	}
	var out []Finding
	if ok {
		managerLogs, err := c.env.FilterLogs(ctx, from, to, ethereum.FilterQuery{Addresses: []common.Address{contracts.AccessManager}})
		if err != nil {
			return c.fail(err)
		}
		otherLogs, err := c.env.FilterLogs(ctx, from, to, ethereum.FilterQuery{Addresses: watched, Topics: [][]common.Hash{topics}})
		if err != nil {
			return c.fail(err)
		}
		logs := append(managerLogs, otherLogs...)
		sort.Slice(logs, func(i, j int) bool {
			if logs[i].BlockNumber != logs[j].BlockNumber {
				return logs[i].BlockNumber < logs[j].BlockNumber
			}
			return logs[i].Index < logs[j].Index
		})
		for _, l := range logs {
			if len(l.Topics) == 0 {
				continue
			}
			var where, event string
			if l.Address == contracts.AccessManager {
				where = "AccessManager"
				event = chain.AccessManagerEvents[l.Topics[0]]
				if event == "" {
					event = "event " + l.Topics[0].Hex()
				}
			} else {
				where, event = names[l.Address], adminTopics[l.Topics[0]]
				if where == "" || event == "" {
					continue
				}
			}
			out = append(out, Finding{Key: logKey(l), Severity: WARN, Once: true, Message: fmt.Sprintf(
				"%s %s %s%s (block %d, tx %s)", where, l.Address.Hex(), event, adminDetail(l, names), l.BlockNumber, l.TxHash.Hex())})
		}
	}
	if err := c.save(eventCursor{EthNext: next}); err != nil {
		return c.fail(err)
	}
	return out
}

// topicDetail prints the indexed arguments (role ids, accounts, addresses).
func topicDetail(l types.Log) string {
	if len(l.Topics) < 2 {
		return ""
	}
	s := " ["
	for i, t := range l.Topics[1:] {
		if i > 0 {
			s += ", "
		}
		switch {
		case [24]byte(t[:24]) == [24]byte{}: // a small number: a role id or a bucket
			s += new(big.Int).SetBytes(t[24:]).String()
		case [12]byte(t[:12]) == [12]byte{}: // an address
			s += common.BytesToAddress(t[12:]).Hex()
		default:
			s += t.Hex()
		}
	}
	return s + "]"
}

// duplicateUpdate: the same client updated twice within window_blocks
// blocks, which pays for a second proof and tx for nothing. On ETH it counts
// SpectreClient refreshes only; on Cosmos every update of the 08-wasm client.
type duplicateUpdate struct {
	base
	p struct {
		WindowBlocks uint64 `json:"window_blocks"`
	}
}

type duplicateUpdateState struct {
	eventCursor
	LastEthBlock     uint64 `json:"last_eth_block"`
	LastEthTx        string `json:"last_eth_tx"`
	LastCosmosHeight int64  `json:"last_cosmos_height"`
	LastCosmosTx     string `json:"last_cosmos_tx"`
}

func (c *duplicateUpdate) Init(env *chain.Env, params json.RawMessage) error {
	c.env = env
	if err := DecodeParams(c, params, &c.p); err != nil {
		return err
	}
	if c.p.WindowBlocks == 0 {
		return fmt.Errorf("duplicate_update: window_blocks must be positive")
	}
	return nil
}

func (c *duplicateUpdate) Needs() []chain.Endpoint {
	return []chain.Endpoint{chain.EthRPC, chain.CosmosRPC}
}

func (c *duplicateUpdate) Run(ctx context.Context) []Finding {
	c.begin()
	var st duplicateUpdateState
	if err := c.load(&st); err != nil {
		return c.fail(err)
	}
	// Refreshes only (updateConsensusState). The per-packet
	// updateApplicationState is not a duplicate: each batch needs its own.
	q := ethereum.FilterQuery{
		Addresses: []common.Address{c.env.Cfg.SpectreClient},
		Topics:    [][]common.Hash{{chain.TopicConsensusStateUpdated}},
	}
	logs, ethNext, err := c.env.ScanLogs(ctx, st.EthNext, q, eventBlocksPerRound)
	if err != nil {
		return c.fail(err)
	}
	var out []Finding
	for _, l := range logs {
		if st.LastEthBlock != 0 && l.BlockNumber-st.LastEthBlock <= c.p.WindowBlocks {
			out = append(out, Finding{Key: logKey(l), Severity: INFO, Once: true, Message: fmt.Sprintf(
				"SpectreClient refreshed (updateConsensusState) twice within %d blocks (block %d tx %s, block %d tx %s): the second proof and tx were probably not needed",
				c.p.WindowBlocks, st.LastEthBlock, st.LastEthTx, l.BlockNumber, l.TxHash.Hex())})
		}
		st.LastEthBlock, st.LastEthTx = l.BlockNumber, l.TxHash.Hex()
	}

	from, to, cosmosNext, ok, err := c.env.CosmosRange(ctx, st.CosmosNext)
	if err != nil {
		return c.fail(err)
	}
	if ok {
		q := fmt.Sprintf("update_client.client_id='%s' AND tx.height>=%d AND tx.height<=%d", c.env.Cfg.CosmosWasmClientID, from, to)
		txs, err := c.env.TxSearch(ctx, q)
		if err != nil {
			return c.fail(err)
		}
		for _, tx := range txs {
			if st.LastCosmosHeight != 0 && tx.Height-st.LastCosmosHeight <= int64(c.p.WindowBlocks) {
				out = append(out, Finding{Key: "cosmos/" + tx.Hash.String(), Severity: INFO, Once: true, Message: fmt.Sprintf(
					"ETH client %s updated twice within %d blocks (height %d tx %s, height %d tx %s): the second update was probably not needed",
					c.env.Cfg.CosmosWasmClientID, c.p.WindowBlocks, st.LastCosmosHeight, st.LastCosmosTx, tx.Height, tx.Hash)})
			}
			st.LastCosmosHeight, st.LastCosmosTx = tx.Height, tx.Hash.String()
		}
	}
	st.EthNext, st.CosmosNext = ethNext, cosmosNext
	if err := c.save(st); err != nil {
		return c.fail(err)
	}
	return out
}

// roleNames are the AccessManager role ids of
// contracts/shared/access/IBCRolesLib.sol.
var roleNames = map[uint64]string{
	0:              "ADMIN_ROLE",
	1:              "RELAYER_ROLE",
	2:              "PAUSER_ROLE",
	3:              "UNPAUSER_ROLE",
	4:              "DELEGATE_SENDER_ROLE",
	5:              "RATE_LIMITER_ROLE",
	6:              "ID_CUSTOMIZER_ROLE",
	7:              "ERC20_CUSTOMIZER_ROLE",
	8:              "MISBEHAVIOUR_SUBMITTER_ROLE",
	9:              "UPGRADER_ROLE",
	10:             "UPGRADE_GUARDIAN_ROLE",
	math.MaxUint64: "PUBLIC_ROLE",
}

func roleName(id uint64) string {
	if n, ok := roleNames[id]; ok {
		return fmt.Sprintf("%s (%d)", n, id)
	}
	return fmt.Sprintf("role %d", id)
}

// bytes32Roles are the OpenZeppelin AccessControl roles of SpectreClient.
var bytes32Roles = map[common.Hash]string{
	{}: "DEFAULT_ADMIN_ROLE",
	crypto.Keccak256Hash([]byte("PROOF_SUBMITTER_ROLE")):        "PROOF_SUBMITTER_ROLE",
	crypto.Keccak256Hash([]byte("MISBEHAVIOUR_SUBMITTER_ROLE")): "MISBEHAVIOUR_SUBMITTER_ROLE",
}

func bytes32Role(h common.Hash) string {
	if n, ok := bytes32Roles[h]; ok {
		return n
	}
	return h.Hex()
}

// methodNames maps a selector to its function name, over the contracts whose
// functions the AccessManager guards.
var methodNames = func() map[[4]byte]string {
	out := map[[4]byte]string{}
	for _, meta := range []*bind.MetaData{
		contractICS26Router.ContractICS26RouterMetaData,
		contractICS20Transfer.ContractICS20TransferMetaData,
		spectreContract.ContractSpectreClientMetaData,
	} {
		parsed, err := meta.GetAbi()
		if err != nil {
			panic(err)
		}
		for _, m := range parsed.Methods {
			var sel [4]byte
			copy(sel[:], m.ID)
			out[sel] = m.RawName
		}
	}
	return out
}()

var (
	topicAMRoleGranted    = chain.EventTopic("RoleGranted(uint64,address,uint32,uint48,bool)")
	topicAMRoleRevoked    = chain.EventTopic("RoleRevoked(uint64,address)")
	topicAMTargetFunction = chain.EventTopic("TargetFunctionRoleUpdated(address,bytes4,uint64)")
)

func topicUint64(h common.Hash) uint64 { return new(big.Int).SetBytes(h[:]).Uint64() }

func topicAddress(h common.Hash) common.Address { return common.BytesToAddress(h[12:]) }

// adminDetail decodes the events admin_events reads into words: role names,
// function names, the new implementation or authority.
func adminDetail(l types.Log, names map[common.Address]string) string {
	t := l.Topics
	switch {
	case t[0] == topicAMRoleGranted && len(t) >= 3:
		return fmt.Sprintf(": %s granted to %s", roleName(topicUint64(t[1])), topicAddress(t[2]).Hex())
	case t[0] == topicAMRoleRevoked && len(t) >= 3:
		return fmt.Sprintf(": %s revoked from %s", roleName(topicUint64(t[1])), topicAddress(t[2]).Hex())
	case t[0] == topicAMTargetFunction && len(t) >= 3 && len(l.Data) >= 4:
		target := topicAddress(t[1])
		where := names[target]
		if where == "" {
			where = target.Hex()
		}
		var sel [4]byte
		copy(sel[:], l.Data[:4])
		method, ok := methodNames[sel]
		if !ok {
			method = fmt.Sprintf("0x%x", sel)
		}
		return fmt.Sprintf(": %s.%s needs %s", where, method, roleName(topicUint64(t[2])))
	case t[0] == chain.TopicRoleGranted && len(t) >= 3:
		return fmt.Sprintf(": %s granted to %s", bytes32Role(t[1]), topicAddress(t[2]).Hex())
	case t[0] == chain.TopicRoleRevoked && len(t) >= 3:
		return fmt.Sprintf(": %s revoked from %s", bytes32Role(t[1]), topicAddress(t[2]).Hex())
	case t[0] == chain.TopicUpgraded && len(t) >= 2:
		return ": implementation " + topicAddress(t[1]).Hex()
	case t[0] == chain.TopicAuthorityUpdated && len(l.Data) >= 32:
		return ": authority " + common.BytesToAddress(l.Data[12:32]).Hex()
	case t[0] == chain.TopicIBCAppAdded:
		if vals, err := routerEvents.Events["IBCAppAdded"].Inputs.NonIndexed().Unpack(l.Data); err == nil && len(vals) == 2 {
			if port, ok := vals[0].(string); ok {
				if app, ok := vals[1].(common.Address); ok {
					return fmt.Sprintf(": port %q app %s", port, app.Hex())
				}
			}
		}
	case t[0] == chain.TopicBucketSet && len(t) >= 2 && len(l.Data) >= 32:
		return fmt.Sprintf(": bucket %d verifier %s", topicUint64(t[1]), common.BytesToAddress(l.Data[12:32]).Hex())
	}
	return topicDetail(l)
}
