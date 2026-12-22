package chain

import (
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Minimal ABIs for the contracts the relayer bindings do not cover.

var erc20ABI = mustABI(`[
 {"type":"function","name":"balanceOf","stateMutability":"view","inputs":[{"name":"owner","type":"address"}],"outputs":[{"name":"","type":"uint256"}]},
 {"type":"function","name":"totalSupply","stateMutability":"view","inputs":[],"outputs":[{"name":"","type":"uint256"}]}
]`)

// rateLimitABI is contracts/apps/ics20/interfaces/IRateLimit.sol (the escrow).
var rateLimitABI = mustABI(`[
 {"type":"function","name":"getRateLimit","stateMutability":"view","inputs":[{"name":"token","type":"address"}],"outputs":[{"name":"","type":"uint256"}]},
 {"type":"function","name":"getDailyUsage","stateMutability":"view","inputs":[{"name":"token","type":"address"}],"outputs":[{"name":"","type":"uint256"}]}
]`)

// accessManagerABI is OpenZeppelin AccessManager's canCall.
var accessManagerABI = mustABI(`[
 {"type":"function","name":"canCall","stateMutability":"view","inputs":[{"name":"caller","type":"address"},{"name":"target","type":"address"},{"name":"selector","type":"bytes4"}],"outputs":[{"name":"immediate","type":"bool"},{"name":"delay","type":"uint32"}]}
]`)

func mustABI(js string) abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(js))
	if err != nil {
		panic(err)
	}
	return parsed
}

// EventTopic is topic0 of an event signature.
func EventTopic(signature string) common.Hash {
	return crypto.Keccak256Hash([]byte(signature))
}

// AccessManagerEvents names OpenZeppelin AccessManager's events by topic0.
var AccessManagerEvents = topicNames(
	"RoleGranted(uint64,address,uint32,uint48,bool)",
	"RoleRevoked(uint64,address)",
	"RoleLabel(uint64,string)",
	"RoleAdminChanged(uint64,uint64)",
	"RoleGuardianChanged(uint64,uint64)",
	"RoleGrantDelayChanged(uint64,uint32,uint48)",
	"TargetClosed(address,bool)",
	"TargetFunctionRoleUpdated(address,bytes4,uint64)",
	"TargetAdminDelayUpdated(address,uint32,uint48)",
	"OperationScheduled(bytes32,uint32,uint48,address,address,bytes)",
	"OperationExecuted(bytes32,uint32)",
	"OperationCanceled(bytes32,uint32)",
)

// Topics of the other events the event checks read.
var (
	TopicUpgraded         = EventTopic("Upgraded(address)")
	TopicAuthorityUpdated = EventTopic("AuthorityUpdated(address)")
	TopicIBCAppAdded      = EventTopic("IBCAppAdded(string,address)")
	TopicRoleGranted      = EventTopic("RoleGranted(bytes32,address,address)")
	TopicRoleRevoked      = EventTopic("RoleRevoked(bytes32,address,address)")
	TopicRoleAdminChanged = EventTopic("RoleAdminChanged(bytes32,bytes32,bytes32)")
	TopicBucketSet        = EventTopic("BucketSet(uint16,address)")
	TopicPaused           = EventTopic("Paused(address)")
	TopicUnpaused         = EventTopic("Unpaused(address)")
	TopicClientFrozen     = EventTopic("ClientFrozen()")
	// TopicConsensusStateUpdated: SpectreClient updateConsensusState, the
	// refresh, on both its Update and NoOp branches. ClientUpdated is not
	// used: every per-packet updateApplicationState emits it too.
	TopicConsensusStateUpdated = EventTopic("ConsensusStateUpdated(uint64,bytes32)")
)

func topicNames(signatures ...string) map[common.Hash]string {
	m := make(map[common.Hash]string, len(signatures))
	for _, sig := range signatures {
		m[EventTopic(sig)] = sig[:strings.IndexByte(sig, '(')]
	}
	return m
}
