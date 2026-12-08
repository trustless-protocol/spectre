// Code generated - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.

package contractUpdateClient

import (
	"errors"
	"math/big"
	"strings"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
)

// Reference imports to suppress errors if they are not otherwise used.
var (
	_ = errors.New
	_ = big.NewInt
	_ = strings.NewReader
	_ = ethereum.NotFound
	_ = bind.Bind
	_ = common.Big1
	_ = types.BloomLookup
	_ = event.NewSubscription
	_ = abi.ConvertType
)

// IICS02ClientMsgsHeight is an auto generated low-level Go binding around an user-defined struct.
type IICS02ClientMsgsHeight struct {
	RevisionNumber uint64
	RevisionHeight uint64
}

// ISpectreClientMsgsBatchProof is an auto generated low-level Go binding around an user-defined struct.
type ISpectreClientMsgsBatchProof struct {
	Proof                  []byte
	Bucket                 uint16
	SignerIndices          []uint32
	PinnedValidatorIndices []uint32
	SignerPubkeys          [][32]byte
	Active                 []bool
}

// ISpectreClientMsgsMsgUpdateApplicationState is an auto generated low-level Go binding around an user-defined struct.
type ISpectreClientMsgsMsgUpdateApplicationState struct {
	TrustedConsensusState ISpectreTendermintMsgsConsensusState
	ProposedHeader        ISpectreTendermintMsgsHeader
	Time                  *big.Int
	Proof                 ISpectreClientMsgsBatchProof
}

// ISpectreClientMsgsVerifyHeaderOutput is an auto generated low-level Go binding around an user-defined struct.
type ISpectreClientMsgsVerifyHeaderOutput struct {
	TrustedConsensusState ISpectreTendermintMsgsConsensusState
	NewConsensusState     ISpectreTendermintMsgsConsensusState
	TrustedHeight         IICS02ClientMsgsHeight
	NewHeight             IICS02ClientMsgsHeight
}

// ISpectreTendermintMsgsBlockCommit is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsBlockCommit struct {
	Height     uint64
	Round      uint32
	BlockId    ISpectreTendermintMsgsBlockId
	CommitSigs []ISpectreTendermintMsgsCommitSig
}

// ISpectreTendermintMsgsBlockHeader is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsBlockHeader struct {
	Version            ISpectreTendermintMsgsVersion
	ChainId            string
	Height             uint64
	Time               *big.Int
	HasLastBlockId     bool
	LastBlockId        ISpectreTendermintMsgsBlockId
	HasLastCommitHash  bool
	LastCommitHash     [32]byte
	HasDataHash        bool
	DataHash           [32]byte
	ValidatorsHash     [32]byte
	NextValidatorsHash [32]byte
	ConsensusHash      [32]byte
	AppHash            [32]byte
	HasLastResultsHash bool
	LastResultsHash    [32]byte
	HasEvidenceHash    bool
	EvidenceHash       [32]byte
	ProposerAddress    []byte
}

// ISpectreTendermintMsgsBlockId is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsBlockId struct {
	HashData      [32]byte
	PartSetHeader ISpectreTendermintMsgsPartSetHeader
}

// ISpectreTendermintMsgsCommitSig is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsCommitSig struct {
	Flag             uint8
	ValidatorAddress [20]byte
}

// ISpectreTendermintMsgsConsensusState is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsConsensusState struct {
	Timestamp          *big.Int
	Root               [32]byte
	NextValidatorsHash [32]byte
}

// ISpectreTendermintMsgsHeader is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsHeader struct {
	SignedHeader  ISpectreTendermintMsgsSignedHeader
	TrustedHeight IICS02ClientMsgsHeight
}

// ISpectreTendermintMsgsPartSetHeader is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsPartSetHeader struct {
	Total    uint32
	HashData [32]byte
}

// ISpectreTendermintMsgsSignedHeader is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsSignedHeader struct {
	Header ISpectreTendermintMsgsBlockHeader
	Commit ISpectreTendermintMsgsBlockCommit
}

// ISpectreTendermintMsgsVersion is an auto generated low-level Go binding around an user-defined struct.
type ISpectreTendermintMsgsVersion struct {
	BlockVersion uint64
	AppVersion   uint64
}

// ContractUpdateClientMetaData contains all meta data concerning the ContractUpdateClient contract.
var ContractUpdateClientMetaData = &bind.MetaData{
	ABI: "[{\"type\":\"constructor\",\"inputs\":[{\"name\":\"signatureVerifier\",\"type\":\"address\",\"internalType\":\"address\"}],\"stateMutability\":\"nonpayable\"},{\"type\":\"function\",\"name\":\"verifyHeader\",\"inputs\":[{\"name\":\"msg_\",\"type\":\"tuple\",\"internalType\":\"structISpectreClientMsgs.MsgUpdateApplicationState\",\"components\":[{\"name\":\"trustedConsensusState\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.ConsensusState\",\"components\":[{\"name\":\"timestamp\",\"type\":\"uint128\",\"internalType\":\"uint128\"},{\"name\":\"root\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"nextValidatorsHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"}]},{\"name\":\"proposedHeader\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.Header\",\"components\":[{\"name\":\"signedHeader\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.SignedHeader\",\"components\":[{\"name\":\"header\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.BlockHeader\",\"components\":[{\"name\":\"version\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.Version\",\"components\":[{\"name\":\"blockVersion\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"appVersion\",\"type\":\"uint64\",\"internalType\":\"uint64\"}]},{\"name\":\"chainId\",\"type\":\"string\",\"internalType\":\"string\"},{\"name\":\"height\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"time\",\"type\":\"uint128\",\"internalType\":\"uint128\"},{\"name\":\"hasLastBlockId\",\"type\":\"bool\",\"internalType\":\"bool\"},{\"name\":\"lastBlockId\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.BlockId\",\"components\":[{\"name\":\"hashData\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"partSetHeader\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.PartSetHeader\",\"components\":[{\"name\":\"total\",\"type\":\"uint32\",\"internalType\":\"uint32\"},{\"name\":\"hashData\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"}]}]},{\"name\":\"hasLastCommitHash\",\"type\":\"bool\",\"internalType\":\"bool\"},{\"name\":\"lastCommitHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"hasDataHash\",\"type\":\"bool\",\"internalType\":\"bool\"},{\"name\":\"dataHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"validatorsHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"nextValidatorsHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"consensusHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"appHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"hasLastResultsHash\",\"type\":\"bool\",\"internalType\":\"bool\"},{\"name\":\"lastResultsHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"hasEvidenceHash\",\"type\":\"bool\",\"internalType\":\"bool\"},{\"name\":\"evidenceHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"proposerAddress\",\"type\":\"bytes\",\"internalType\":\"bytes\"}]},{\"name\":\"commit\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.BlockCommit\",\"components\":[{\"name\":\"height\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"round\",\"type\":\"uint32\",\"internalType\":\"uint32\"},{\"name\":\"blockId\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.BlockId\",\"components\":[{\"name\":\"hashData\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"partSetHeader\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.PartSetHeader\",\"components\":[{\"name\":\"total\",\"type\":\"uint32\",\"internalType\":\"uint32\"},{\"name\":\"hashData\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"}]}]},{\"name\":\"commitSigs\",\"type\":\"tuple[]\",\"internalType\":\"structISpectreTendermintMsgs.CommitSig[]\",\"components\":[{\"name\":\"flag\",\"type\":\"uint8\",\"internalType\":\"enumISpectreTendermintMsgs.CommitSigFlag\"},{\"name\":\"validatorAddress\",\"type\":\"bytes20\",\"internalType\":\"bytes20\"}]}]}]},{\"name\":\"trustedHeight\",\"type\":\"tuple\",\"internalType\":\"structIICS02ClientMsgs.Height\",\"components\":[{\"name\":\"revisionNumber\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"revisionHeight\",\"type\":\"uint64\",\"internalType\":\"uint64\"}]}]},{\"name\":\"time\",\"type\":\"uint128\",\"internalType\":\"uint128\"},{\"name\":\"proof\",\"type\":\"tuple\",\"internalType\":\"structISpectreClientMsgs.BatchProof\",\"components\":[{\"name\":\"proof\",\"type\":\"bytes\",\"internalType\":\"bytes\"},{\"name\":\"bucket\",\"type\":\"uint16\",\"internalType\":\"uint16\"},{\"name\":\"signerIndices\",\"type\":\"uint32[]\",\"internalType\":\"uint32[]\"},{\"name\":\"pinnedValidatorIndices\",\"type\":\"uint32[]\",\"internalType\":\"uint32[]\"},{\"name\":\"signerPubkeys\",\"type\":\"bytes32[]\",\"internalType\":\"bytes32[]\"},{\"name\":\"active\",\"type\":\"bool[]\",\"internalType\":\"bool[]\"}]}]}],\"outputs\":[{\"name\":\"\",\"type\":\"tuple\",\"internalType\":\"structISpectreClientMsgs.VerifyHeaderOutput\",\"components\":[{\"name\":\"trustedConsensusState\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.ConsensusState\",\"components\":[{\"name\":\"timestamp\",\"type\":\"uint128\",\"internalType\":\"uint128\"},{\"name\":\"root\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"nextValidatorsHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"}]},{\"name\":\"newConsensusState\",\"type\":\"tuple\",\"internalType\":\"structISpectreTendermintMsgs.ConsensusState\",\"components\":[{\"name\":\"timestamp\",\"type\":\"uint128\",\"internalType\":\"uint128\"},{\"name\":\"root\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"nextValidatorsHash\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"}]},{\"name\":\"trustedHeight\",\"type\":\"tuple\",\"internalType\":\"structIICS02ClientMsgs.Height\",\"components\":[{\"name\":\"revisionNumber\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"revisionHeight\",\"type\":\"uint64\",\"internalType\":\"uint64\"}]},{\"name\":\"newHeight\",\"type\":\"tuple\",\"internalType\":\"structIICS02ClientMsgs.Height\",\"components\":[{\"name\":\"revisionNumber\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"revisionHeight\",\"type\":\"uint64\",\"internalType\":\"uint64\"}]}]}],\"stateMutability\":\"nonpayable\"},{\"type\":\"error\",\"name\":\"ChainIdMismatch\",\"inputs\":[{\"name\":\"expected\",\"type\":\"string\",\"internalType\":\"string\"},{\"name\":\"actual\",\"type\":\"string\",\"internalType\":\"string\"}]},{\"type\":\"error\",\"name\":\"ConsensusStateHashMismatch\",\"inputs\":[{\"name\":\"expected\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"},{\"name\":\"actual\",\"type\":\"bytes32\",\"internalType\":\"bytes32\"}]},{\"type\":\"error\",\"name\":\"ConsensusStateNotFound\",\"inputs\":[]},{\"type\":\"error\",\"name\":\"DirectCallNotAllowed\",\"inputs\":[]},{\"type\":\"error\",\"name\":\"FailedToVerifyHeader\",\"inputs\":[{\"name\":\"description\",\"type\":\"string\",\"internalType\":\"string\"}]},{\"type\":\"error\",\"name\":\"InvalidChainIdLength\",\"inputs\":[]},{\"type\":\"error\",\"name\":\"InvalidChainPrefixLength\",\"inputs\":[]},{\"type\":\"error\",\"name\":\"InvalidHeaderHeight\",\"inputs\":[{\"name\":\"height\",\"type\":\"uint64\",\"internalType\":\"uint64\"}]},{\"type\":\"error\",\"name\":\"MismatchedRevisionHeights\",\"inputs\":[{\"name\":\"expected\",\"type\":\"uint64\",\"internalType\":\"uint64\"},{\"name\":\"actual\",\"type\":\"uint64\",\"internalType\":\"uint64\"}]},{\"type\":\"error\",\"name\":\"ProofVerificationFailed\",\"inputs\":[]}]",
	Bin: "0x60c034607457601f611fef38819003918201601f19168301916001600160401b03831184841017607857808492602094604052833981010312607457516001600160a01b038116908190036074576080523060a052604051611f62908161008d823960805181610c5b015260a05181607b0152f35b5f80fd5b634e487b7160e01b5f52604160045260245ffdfe60806040526004361015610011575f80fd5b5f3560e01c631b38229714610024575f80fd5b34610eab576020366003190112610eab5760043567ffffffffffffffff8111610eab5736819003600319016004820160c08212610eab576100636116cf565b5073ffffffffffffffffffffffffffffffffffffffff7f00000000000000000000000000000000000000000000000000000000000000001630146116135767ffffffffffffffff7f5e9f695da54d5993169597b18a19a3159f4a62cbfd7f6669a996ca09c6df1702541692604051936100dd60408661168f565b6040515f7f5e9f695da54d5993169597b18a19a3159f4a62cbfd7f6669a996ca09c6df1700548060011c9160018216918215611609575b6020841083146115f55783855284929081156115d65750600114611558575b61013f9250038261168f565b8552602085019081527f5e9f695da54d5993169597b18a19a3159f4a62cbfd7f6669a996ca09c6df17035463ffffffff8082169160481c16956040805161018760608261168f565b815161019281611657565b60ff7f5e9f695da54d5993169597b18a19a3159f4a62cbfd7f6669a996ca09c6df170154818116835260081c1660208201528152602081019384520196875260648401966101e0888761172a565b926101ed6084870161173f565b9261022061021b61021461020a6102048980611791565b806117a6565b60408101906117bc565b369161180b565b61191e565b6020810167ffffffffffffffff815116602088019067ffffffffffffffff61024783611767565b16810361151657506102a7886102a261027a606061027461020467ffffffffffffffff8951169580611791565b01611767565b936040519261028884611657565b835267ffffffffffffffff6020840195168552369061187a565b611bce565b600381101561150257600281149081156114f7575b506114d9575067ffffffffffffffff808951169151160361147f57506102e56102048680611791565b8036036102c08112610eab5760405191610260830183811067ffffffffffffffff82111761146b5760405261031a368261187a565b8352604081013567ffffffffffffffff8111610eab57810136601f82011215610eab5761034e90369060208135910161180b565b916020840192835261036260608301611865565b604085015261037360808301611753565b606085015261038460a083016118b0565b6080850152606060bf19820112610eab5760408051916103a383611657565b60c0840135835260df190112610eab576040516103bf81611657565b60e083013563ffffffff81168103610eab5781526101008301356020820152602082015260a08401526103f561012082016118b0565b60c084015261014081013560e084015261041261016082016118b0565b6101008401526101808101356101208401526101a08101356101408401526101c08101356101608401526101e08101356101808401526102008101356101a084015261046161022082016118b0565b6101c08401526102408101356101e084015261048061026082016118b0565b6102008401526102808101356102208401526102a08101359067ffffffffffffffff8211610eab570136601f82011215610eab576104dd916104cc6104d892369060208135910161180b565b61024085015251611c6c565b611ccf565b906101e0604051926104ef828561168f565b600e845260208401601f19830136823783515f9067ffffffffffffffff8151168061144e575b50602081019067ffffffffffffffff82511680611423575b5061053a61056793611c3a565b915f9167ffffffffffffffff8151166113fb575b5067ffffffffffffffff8151166113db575b5050611ccf565b9085511561128857528351600110156112885760408401526105996104d867ffffffffffffffff604085015116611d22565b8351600210156112885760608401526001600160801b036060830151165f906001600160801b03633b9aca008204169081151590816113bf575b633b9aca006001600160801b0391061680151580611393575b6105f861060c95611c3a565b935f93611377575b5061135c575050611ccf565b835160031015611288576080840152608082015115155f146113365760a082015160208101519061064363ffffffff835116611e4f565b80600101908160011161104c5760230180911161104c5761066661069f91611c3a565b9260086020850153602061069561068f61068963ffffffff855116600189611eb2565b87611e85565b86611e9c565b9101519084611f3d565b5081516106ab81611e4f565b602301928360231161104c57610701826106fb6106f56106d96106d46107079761070d9a611911565b611c3a565b96600a60208901536106ec600189611e9c565b90519088611f3d565b86611e85565b85611eb2565b83611f15565b50611ccf565b8351600410156112885760a084015260c082015115611310576107366104d860e0840151611d58565b8351600510156112885760c0840152610100820151156112ea576107616104d8610120840151611d58565b8351600610156112885760e08401526107816104d8610140840151611d58565b835160071015611288576101008401526107a26104d8610160840151611d58565b835160081015611288576101208401526107c36104d8610180840151611d58565b835160091015611288576101408401526107e46104d86101a0840151611d58565b8351600a1015611288576101608401526101c0820151156112c3576104d861080e91830151611d58565b8251600b1015611288576101808301526102008101511561129c5761083a6104d8610220830151611d58565b905b8251600c1015611288576102406104d89161085e936101a08601520151611c6c565b908051600d10156112885761087c916101c08201525f815191611d8e565b604061089561088b8880611791565b602081019061177c565b01350361121d5763ffffffff6108ae9151925116611b96565b6001600160801b03806108c08a61173f565b1694169384109081156111e3575b50611178576108eb60806108e56102048780611791565b0161173f565b6001600160801b03806108fd8a61173f565b169116111561110e5761091961021461020a6102048780611791565b602081519101209060208151910120036110ca5761094563ffffffff6001600160801b03925116611b96565b16016001600160801b03811161104c576001600160801b038061097060806108e56102048780611791565b92169116101561106057600167ffffffffffffffff61099160408401611767565b16019067ffffffffffffffff821161104c5767ffffffffffffffff91826109c060606102746102048680611791565b9116928391161115610fbb575b50506040519060208201926001600160801b036109e986611753565b16845260248101359384604085015260448201359384606082015260608152610a1360808261168f565b51902067ffffffffffffffff610a2e60406102748b8a61172a565b165f527f5e9f695da54d5993169597b18a19a3159f4a62cbfd7f6669a996ca09c6df170460205260405f20548015610f9357808203610f65575050610a8060a4610a78898861172a565b92018661177c565b610a8d61088b8380611791565b9167ffffffffffffffff80610ab36060610274610204610aac89611767565b9680611791565b16911614610ac083611767565b9015610f485750610ad082611767565b91602081013563ffffffff8116809103610eab5767ffffffffffffffff60405194610afa8661163b565b168452602084019081526040808501920135825260208301359361ffff8516809503610eab57610b2a84806117bc565b9094610b4a82610b3d60808401846118bd565b92909360a08101906118bd565b9490986040519a7fb82cc6cd000000000000000000000000000000000000000000000000000000008c5260048c015260e060248c01528160e48c01526101048b01375f610104828b010152601f80199101168801916003196101048a8503010160448a0152816101048401527f07ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff8211610eab57610104908997989695949360409360051b80926101248301370101826020820160031960208a8503010160648a0152520193905f5b818110610f1d575050509367ffffffffffffffff8493928160209751166084860152511660a48401525160c483015203815f73ffffffffffffffffffffffffffffffffffffffff7f0000000000000000000000000000000000000000000000000000000000000000165af1908115610f12575f91610ed7575b5015610eaf575167ffffffffffffffff1691610ca56116cf565b50610cb0868561172a565b604001610cbc90611767565b9060405191610cca83611657565b84835267ffffffffffffffff166020830152610ce6878661172a565b80610cf091611791565b80610cfa916117a6565b606001610d0690611767565b60405194610d1386611657565b855267ffffffffffffffff166020850152610d2e878661172a565b80610d3891611791565b80610d42916117a6565b608001610d4e9061173f565b96610d59818761172a565b80610d6391611791565b80610d6d916117a6565b610200013590610d7d908761172a565b80610d8791611791565b80610d91916117a6565b6101c001359060405198610da48a61163b565b6001600160801b031689526020890152604088015260405195610dc687611673565b606013610eab5761014096610ea995610e8794610e6693610df260405193610ded8561163b565b611753565b8352602083015260408201528752602087019081526040870192835260608701948552610e40604051809851604080916001600160801b038151168452602081015160208501520151910152565b5180516001600160801b03166060880152602081015160808801526040015160a0870152565b5160c085019067ffffffffffffffff60208092828151168552015116910152565b5161010083019067ffffffffffffffff60208092828151168552015116910152565bf35b5f80fd5b7fd611c318000000000000000000000000000000000000000000000000000000005f5260045ffd5b90506020813d602011610f0a575b81610ef26020938361168f565b81010312610eab57518015158103610eab575f610c8b565b3d9150610ee5565b6040513d5f823e3d90fd5b91969550919293602080600192610f338a6118b0565b15158152019701910191879596949392610c12565b67ffffffffffffffff906390f4dbed60e01b5f521660045260245ffd5b7f6d23e8a3000000000000000000000000000000000000000000000000000000005f5260045260245260445ffd5b7f5b48b457000000000000000000000000000000000000000000000000000000005f5260045ffd5b610fd660606102746102048467ffffffffffffffff95611791565b1603610fe3575f806109cd565b608460405162461bcd60e51b8152602060048201526024808201527f696e76616c696420626c6f636b3a206e6f6e20696e6372656173696e6720686560448201527f69676874000000000000000000000000000000000000000000000000000000006064820152fd5b634e487b7160e01b5f52601160045260245ffd5b608460405162461bcd60e51b815260206004820152602860248201527f696e76616c696420626c6f636b3a206865616465722069732066726f6d20746860448201527f65206675747572650000000000000000000000000000000000000000000000006064820152fd5b606460405162461bcd60e51b815260206004820152602060248201527f696e76616c696420626c6f636b3a20636861696e2d6964206d69736d617463686044820152fd5b608460405162461bcd60e51b815260206004820152602560248201527f696e76616c696420626c6f636b3a206e6f6e206d6f6e6f746f6e69632062667460448201527f2074696d650000000000000000000000000000000000000000000000000000006064820152fd5b608460405163f492ef2b60e01b815260206004820152603c60248201527f696e76616c696420626c6f636b3a20756e74727573746564207374617465206960448201527f73206f757473696465206f66207472757374696e6720706572696f64000000006064820152fd5b90506001600160801b036111f68961173f565b168403906001600160801b03821161104c576001600160801b03809116911610155f6108ce565b608460405163f492ef2b60e01b815260206004820152602360248201527f696e76616c696420626c6f636b3a206865616465722068617368206d69736d6160448201527f74636800000000000000000000000000000000000000000000000000000000006064820152fd5b634e487b7160e01b5f52603260045260245ffd5b7f6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d9061083c565b507f6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d61080e565b7f6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d610761565b7f6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d610736565b7f6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d61070d565b61136961136f9284611e6e565b83611eb2565b505f80610560565b61138c91935060086020860153600185611eb2565b915f610600565b61139c82611e4f565b6001018060011161104c576113b76105f89161060c97611911565b9550506105ec565b92506113ca82611e4f565b6001018060011161104c57926105d3565b67ffffffffffffffff6113f161136f9385611e6e565b9151169083611eb2565b61141c91925067ffffffffffffffff90600860208601535116600184611eb2565b905f61054e565b61142c90611e4f565b6001018060011161104c5761144761053a9161056795611911565b935061052d565b611459919250611e4f565b6001018060011161104c57905f610515565b634e487b7160e01b5f52604160045260245ffd5b6114d56114c3925191516040519384937ff6b6676b000000000000000000000000000000000000000000000000000000008552604060048601526044850190611841565b83810360031901602485015290611841565b0390fd5b67ffffffffffffffff9051166390f4dbed60e01b5f5260045260245ffd5b60019150145f6102bc565b634e487b7160e01b5f52602160045260245ffd5b61152867ffffffffffffffff92611767565b907f55bace6f000000000000000000000000000000000000000000000000000000005f526004521660245260445ffd5b507f5e9f695da54d5993169597b18a19a3159f4a62cbfd7f6669a996ca09c6df17005f90815290917fa4cc147281017aae47c0db3f306061a3149e6999ca67777149d3e595a1e6b4be5b8183106115ba57505090602061013f92820101610133565b60209193508060019154838588010152019101909183926115a2565b6020925061013f94915060ff191682840152151560051b820101610133565b634e487b7160e01b5f52602260045260245ffd5b92607f1692610114565b7f3921c703000000000000000000000000000000000000000000000000000000005f5260045ffd5b6060810190811067ffffffffffffffff82111761146b57604052565b6040810190811067ffffffffffffffff82111761146b57604052565b6080810190811067ffffffffffffffff82111761146b57604052565b90601f8019910116810190811067ffffffffffffffff82111761146b57604052565b604051906116be8261163b565b5f6040838281528260208201520152565b604051906116dc82611673565b816116e56116b1565b81526116ef6116b1565b602082015260405161170081611657565b5f81525f6020820152604082015260606040519161171d83611657565b5f83525f60208401520152565b903590605e1981360301821215610eab570190565b356001600160801b0381168103610eab5790565b35906001600160801b0382168203610eab57565b3567ffffffffffffffff81168103610eab5790565b90359060be1981360301821215610eab570190565b903590603e1981360301821215610eab570190565b9035906102be1981360301821215610eab570190565b903590601e1981360301821215610eab570180359067ffffffffffffffff8211610eab57602001918136038313610eab57565b67ffffffffffffffff811161146b57601f01601f191660200190565b929192611817826117ef565b91611825604051938461168f565b829481845281830111610eab578281602093845f960137010152565b805180835260209291819084018484015e5f828201840152601f01601f1916010190565b359067ffffffffffffffff82168203610eab57565b9190826040910312610eab5760405161189281611657565b60206118ab8183956118a381611865565b855201611865565b910152565b35908115158203610eab57565b903590601e1981360301821215610eab570180359067ffffffffffffffff8211610eab57602001918160051b36038313610eab57565b9190820391821161104c57565b908151811015611288570160200190565b9190820180921161104c57565b60405161192a81611657565b606081525f60208201525080518015908115611b8a575b50611b62575f19908051805b611aea575b505f198214611adc57600182019081831161104c577f30000000000000000000000000000000000000000000000000000000000000007fff000000000000000000000000000000000000000000000000000000000000006119b38484611900565b51161480611ac8575b611ab8575f5b8151831015611a4d576119d58383611900565b5160f81c603081108015611a43575b611a315767ffffffffffffffff60ff8192602f19011681600a850216011691168110611a15576001909201916119c2565b5091505060405190611a2682611657565b81525f602082015290565b505091505060405190611a2682611657565b50603981116119e4565b9150916001811190811591611aac575b50611a845767ffffffffffffffff9060405192611a7984611657565b835216602082015290565b7fe131a1dc000000000000000000000000000000000000000000000000000000005f5260045ffd5b602b915010155f611a5d565b91505060405190611a2682611657565b506002611ad68483516118f3565b116119bc565b6040519150611a2682611657565b5f19810181811161104c577f2d000000000000000000000000000000000000000000000000000000000000007fff00000000000000000000000000000000000000000000000000000000000000611b418386611900565b511614611b585750801561104c575f19018061194d565b92505f9050611952565b7fa4482ffc000000000000000000000000000000000000000000000000000000005f5260045ffd5b6040915010155f611941565b6001600160801b03633b9aca00911602906001600160801b03821691820361104c57565b80518210156112885760209160051b010190565b67ffffffffffffffff81511667ffffffffffffffff835116908181105f14611bf857505050505f90565b1115611c05575050600290565b602067ffffffffffffffff81819301511692015116908181105f14611c2a5750505f90565b1115611c3557600290565b600190565b90611c44826117ef565b611c51604051918261168f565b8281528092611c62601f19916117ef565b0190602036910137565b805115611cb357611c7d8151611e4f565b6001018060011161104c57611c9a6106d4611caf92845190611911565b91600a60208401536107018151600185611eb2565b5090565b50604051611cc260208261168f565b5f80825236602083013790565b80516001810180911161104c57611ce590611c3a565b8051156112885760209181611d01845f94019284845382611eeb565b50604051918291518091835e8101838152039060025afa15610f12575f5190565b8015611cb357611d3181611e4f565b6001018060011161104c57611d48611caf91611c3a565b9160086020840153600183611eb2565b611caf60405191611d6a60608461168f565b602283526040366020850137600a6020840153611d88600184611e9c565b83611f3d565b929192611d9b82856118f3565b9360018514611e3f5760015b8060011b9086821015611dba5750611da7565b939495505090611dd4611dcd8486611911565b8583611d8e565b611de893611de29195611911565b90611d8e565b90604051611df760808261168f565b6041815260208101906060368337805115611288576020935f936001845360218301526041820152604051918291518091835e8101838152039060025afa15610f12575f5190565b50611e4b929350611bba565b5190565b906001915b6080811015611e605750565b60019060071c920191611e54565b6020826010920101536001810180911161104c5790565b6020826012920101536001810180911161104c5790565b60208281920101536001810180911161104c5790565b9092919083016020015b6080821015611ed057906001929391530190565b600180916080607f85161781530193019060071c9092611ebc565b908051918215611f0d576021602084930191015e6001018060011161104c5790565b505050600190565b825191928215611f375783916020611f3495818694019201015e611911565b90565b50505090565b816020919392930101526020810180911161104c579056fea164736f6c6343000825000a",
}

// ContractUpdateClientABI is the input ABI used to generate the binding from.
// Deprecated: Use ContractUpdateClientMetaData.ABI instead.
var ContractUpdateClientABI = ContractUpdateClientMetaData.ABI

// ContractUpdateClientBin is the compiled bytecode used for deploying new contracts.
// Deprecated: Use ContractUpdateClientMetaData.Bin instead.
var ContractUpdateClientBin = ContractUpdateClientMetaData.Bin

// DeployContractUpdateClient deploys a new Ethereum contract, binding an instance of ContractUpdateClient to it.
func DeployContractUpdateClient(auth *bind.TransactOpts, backend bind.ContractBackend, signatureVerifier common.Address) (common.Address, *types.Transaction, *ContractUpdateClient, error) {
	parsed, err := ContractUpdateClientMetaData.GetAbi()
	if err != nil {
		return common.Address{}, nil, nil, err
	}
	if parsed == nil {
		return common.Address{}, nil, nil, errors.New("GetABI returned nil")
	}

	address, tx, contract, err := bind.DeployContract(auth, *parsed, common.FromHex(ContractUpdateClientBin), backend, signatureVerifier)
	if err != nil {
		return common.Address{}, nil, nil, err
	}
	return address, tx, &ContractUpdateClient{ContractUpdateClientCaller: ContractUpdateClientCaller{contract: contract}, ContractUpdateClientTransactor: ContractUpdateClientTransactor{contract: contract}, ContractUpdateClientFilterer: ContractUpdateClientFilterer{contract: contract}}, nil
}

// ContractUpdateClient is an auto generated Go binding around an Ethereum contract.
type ContractUpdateClient struct {
	ContractUpdateClientCaller     // Read-only binding to the contract
	ContractUpdateClientTransactor // Write-only binding to the contract
	ContractUpdateClientFilterer   // Log filterer for contract events
}

// ContractUpdateClientCaller is an auto generated read-only Go binding around an Ethereum contract.
type ContractUpdateClientCaller struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// ContractUpdateClientTransactor is an auto generated write-only Go binding around an Ethereum contract.
type ContractUpdateClientTransactor struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// ContractUpdateClientFilterer is an auto generated log filtering Go binding around an Ethereum contract events.
type ContractUpdateClientFilterer struct {
	contract *bind.BoundContract // Generic contract wrapper for the low level calls
}

// ContractUpdateClientSession is an auto generated Go binding around an Ethereum contract,
// with pre-set call and transact options.
type ContractUpdateClientSession struct {
	Contract     *ContractUpdateClient // Generic contract binding to set the session for
	CallOpts     bind.CallOpts         // Call options to use throughout this session
	TransactOpts bind.TransactOpts     // Transaction auth options to use throughout this session
}

// ContractUpdateClientCallerSession is an auto generated read-only Go binding around an Ethereum contract,
// with pre-set call options.
type ContractUpdateClientCallerSession struct {
	Contract *ContractUpdateClientCaller // Generic contract caller binding to set the session for
	CallOpts bind.CallOpts               // Call options to use throughout this session
}

// ContractUpdateClientTransactorSession is an auto generated write-only Go binding around an Ethereum contract,
// with pre-set transact options.
type ContractUpdateClientTransactorSession struct {
	Contract     *ContractUpdateClientTransactor // Generic contract transactor binding to set the session for
	TransactOpts bind.TransactOpts               // Transaction auth options to use throughout this session
}

// ContractUpdateClientRaw is an auto generated low-level Go binding around an Ethereum contract.
type ContractUpdateClientRaw struct {
	Contract *ContractUpdateClient // Generic contract binding to access the raw methods on
}

// ContractUpdateClientCallerRaw is an auto generated low-level read-only Go binding around an Ethereum contract.
type ContractUpdateClientCallerRaw struct {
	Contract *ContractUpdateClientCaller // Generic read-only contract binding to access the raw methods on
}

// ContractUpdateClientTransactorRaw is an auto generated low-level write-only Go binding around an Ethereum contract.
type ContractUpdateClientTransactorRaw struct {
	Contract *ContractUpdateClientTransactor // Generic write-only contract binding to access the raw methods on
}

// NewContractUpdateClient creates a new instance of ContractUpdateClient, bound to a specific deployed contract.
func NewContractUpdateClient(address common.Address, backend bind.ContractBackend) (*ContractUpdateClient, error) {
	contract, err := bindContractUpdateClient(address, backend, backend, backend)
	if err != nil {
		return nil, err
	}
	return &ContractUpdateClient{ContractUpdateClientCaller: ContractUpdateClientCaller{contract: contract}, ContractUpdateClientTransactor: ContractUpdateClientTransactor{contract: contract}, ContractUpdateClientFilterer: ContractUpdateClientFilterer{contract: contract}}, nil
}

// NewContractUpdateClientCaller creates a new read-only instance of ContractUpdateClient, bound to a specific deployed contract.
func NewContractUpdateClientCaller(address common.Address, caller bind.ContractCaller) (*ContractUpdateClientCaller, error) {
	contract, err := bindContractUpdateClient(address, caller, nil, nil)
	if err != nil {
		return nil, err
	}
	return &ContractUpdateClientCaller{contract: contract}, nil
}

// NewContractUpdateClientTransactor creates a new write-only instance of ContractUpdateClient, bound to a specific deployed contract.
func NewContractUpdateClientTransactor(address common.Address, transactor bind.ContractTransactor) (*ContractUpdateClientTransactor, error) {
	contract, err := bindContractUpdateClient(address, nil, transactor, nil)
	if err != nil {
		return nil, err
	}
	return &ContractUpdateClientTransactor{contract: contract}, nil
}

// NewContractUpdateClientFilterer creates a new log filterer instance of ContractUpdateClient, bound to a specific deployed contract.
func NewContractUpdateClientFilterer(address common.Address, filterer bind.ContractFilterer) (*ContractUpdateClientFilterer, error) {
	contract, err := bindContractUpdateClient(address, nil, nil, filterer)
	if err != nil {
		return nil, err
	}
	return &ContractUpdateClientFilterer{contract: contract}, nil
}

// bindContractUpdateClient binds a generic wrapper to an already deployed contract.
func bindContractUpdateClient(address common.Address, caller bind.ContractCaller, transactor bind.ContractTransactor, filterer bind.ContractFilterer) (*bind.BoundContract, error) {
	parsed, err := ContractUpdateClientMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	return bind.NewBoundContract(address, *parsed, caller, transactor, filterer), nil
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_ContractUpdateClient *ContractUpdateClientRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _ContractUpdateClient.Contract.ContractUpdateClientCaller.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_ContractUpdateClient *ContractUpdateClientRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _ContractUpdateClient.Contract.ContractUpdateClientTransactor.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_ContractUpdateClient *ContractUpdateClientRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _ContractUpdateClient.Contract.ContractUpdateClientTransactor.contract.Transact(opts, method, params...)
}

// Call invokes the (constant) contract method with params as input values and
// sets the output to result. The result type might be a single field for simple
// returns, a slice of interfaces for anonymous returns and a struct for named
// returns.
func (_ContractUpdateClient *ContractUpdateClientCallerRaw) Call(opts *bind.CallOpts, result *[]interface{}, method string, params ...interface{}) error {
	return _ContractUpdateClient.Contract.contract.Call(opts, result, method, params...)
}

// Transfer initiates a plain transaction to move funds to the contract, calling
// its default method if one is available.
func (_ContractUpdateClient *ContractUpdateClientTransactorRaw) Transfer(opts *bind.TransactOpts) (*types.Transaction, error) {
	return _ContractUpdateClient.Contract.contract.Transfer(opts)
}

// Transact invokes the (paid) contract method with params as input values.
func (_ContractUpdateClient *ContractUpdateClientTransactorRaw) Transact(opts *bind.TransactOpts, method string, params ...interface{}) (*types.Transaction, error) {
	return _ContractUpdateClient.Contract.contract.Transact(opts, method, params...)
}

// VerifyHeader is a paid mutator transaction binding the contract method 0x1b382297.
//
// Solidity: function verifyHeader(((uint128,bytes32,bytes32),((((uint64,uint64),string,uint64,uint128,bool,(bytes32,(uint32,bytes32)),bool,bytes32,bool,bytes32,bytes32,bytes32,bytes32,bytes32,bool,bytes32,bool,bytes32,bytes),(uint64,uint32,(bytes32,(uint32,bytes32)),(uint8,bytes20)[])),(uint64,uint64)),uint128,(bytes,uint16,uint32[],uint32[],bytes32[],bool[])) msg_) returns(((uint128,bytes32,bytes32),(uint128,bytes32,bytes32),(uint64,uint64),(uint64,uint64)))
func (_ContractUpdateClient *ContractUpdateClientTransactor) VerifyHeader(opts *bind.TransactOpts, msg_ ISpectreClientMsgsMsgUpdateApplicationState) (*types.Transaction, error) {
	return _ContractUpdateClient.contract.Transact(opts, "verifyHeader", msg_)
}

// VerifyHeader is a paid mutator transaction binding the contract method 0x1b382297.
//
// Solidity: function verifyHeader(((uint128,bytes32,bytes32),((((uint64,uint64),string,uint64,uint128,bool,(bytes32,(uint32,bytes32)),bool,bytes32,bool,bytes32,bytes32,bytes32,bytes32,bytes32,bool,bytes32,bool,bytes32,bytes),(uint64,uint32,(bytes32,(uint32,bytes32)),(uint8,bytes20)[])),(uint64,uint64)),uint128,(bytes,uint16,uint32[],uint32[],bytes32[],bool[])) msg_) returns(((uint128,bytes32,bytes32),(uint128,bytes32,bytes32),(uint64,uint64),(uint64,uint64)))
func (_ContractUpdateClient *ContractUpdateClientSession) VerifyHeader(msg_ ISpectreClientMsgsMsgUpdateApplicationState) (*types.Transaction, error) {
	return _ContractUpdateClient.Contract.VerifyHeader(&_ContractUpdateClient.TransactOpts, msg_)
}

// VerifyHeader is a paid mutator transaction binding the contract method 0x1b382297.
//
// Solidity: function verifyHeader(((uint128,bytes32,bytes32),((((uint64,uint64),string,uint64,uint128,bool,(bytes32,(uint32,bytes32)),bool,bytes32,bool,bytes32,bytes32,bytes32,bytes32,bytes32,bool,bytes32,bool,bytes32,bytes),(uint64,uint32,(bytes32,(uint32,bytes32)),(uint8,bytes20)[])),(uint64,uint64)),uint128,(bytes,uint16,uint32[],uint32[],bytes32[],bool[])) msg_) returns(((uint128,bytes32,bytes32),(uint128,bytes32,bytes32),(uint64,uint64),(uint64,uint64)))
func (_ContractUpdateClient *ContractUpdateClientTransactorSession) VerifyHeader(msg_ ISpectreClientMsgsMsgUpdateApplicationState) (*types.Transaction, error) {
	return _ContractUpdateClient.Contract.VerifyHeader(&_ContractUpdateClient.TransactOpts, msg_)
}
