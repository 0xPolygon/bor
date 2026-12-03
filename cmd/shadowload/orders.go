package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Polymarket exchanges on mainnet (FACTS.md §1). All three use the same Order
// tuple and EIP-712 Order type.
var (
	exV3      = common.HexToAddress("0xe3333700cA9d93003F00f0F71f8515005f6c00Aa")
	ctfV2     = common.HexToAddress("0xE111180000d2663C0091e4f400237545B87B996B")
	negRiskV2 = common.HexToAddress("0xe2222d279d744050d28e00520010520000310F59")

	exchangeName = map[common.Address]string{exV3: "V3", ctfV2: "CTFV2", negRiskV2: "NegRiskV2"}
)

const (
	orderTuple = "(uint256,address,address,uint256,uint256,uint256,uint8,uint8,uint256,bytes32,bytes32,bytes)"
	orderType  = "Order(uint256 salt,address maker,address signer,uint256 tokenId,uint256 makerAmount,uint256 takerAmount,uint8 side,uint8 signatureType,uint256 timestamp,bytes32 metadata,bytes32 builder)"

	sigEOA   = 0
	sigProxy = 1
	sigSafe  = 2
	sig1271  = 3
)

var (
	orderTypeHash = crypto.Keccak256Hash([]byte(orderType))
	domainType    = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	walletDomain  = crypto.Keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract,bytes32 salt)"))
)

// Order mirrors the on-chain tuple (abi field names must match the tuple order).
type Order struct {
	Salt          *big.Int
	Maker         common.Address
	Signer        common.Address
	TokenId       *big.Int
	MakerAmount   *big.Int
	TakerAmount   *big.Int
	Side          uint8
	SignatureType uint8
	Timestamp     *big.Int
	Metadata      [32]byte
	Builder       [32]byte
	Signature     []byte
}

var (
	abiV3 = mustABI(`[{"type":"function","name":"matchOrders","inputs":[
		{"name":"taker","type":"tuple","components":` + tupleJSON + `},
		{"name":"makers","type":"tuple[]","components":` + tupleJSON + `},
		{"name":"takerFill","type":"uint256[]"},
		{"name":"makerFill","type":"uint256[]"},
		{"name":"extra","type":"tuple","components":[{"name":"a","type":"uint256"},{"name":"b","type":"uint256"},{"name":"c","type":"uint256"}]}]},
	{"type":"function","name":"executeBatch","inputs":[{"name":"items","type":"tuple[]","components":[
		{"name":"id","type":"bytes32"},{"name":"gasLimit","type":"uint256"},{"name":"data","type":"bytes"}]}]}]`)
	abiV2 = mustABI(`[{"type":"function","name":"matchOrders","inputs":[
		{"name":"conditionId","type":"bytes32"},
		{"name":"taker","type":"tuple","components":` + tupleJSON + `},
		{"name":"makers","type":"tuple[]","components":` + tupleJSON + `},
		{"name":"takerFill","type":"uint256"},
		{"name":"makerFill","type":"uint256[]"},
		{"name":"fee","type":"uint256"},
		{"name":"makerFees","type":"uint256[]"}]}]`)
)

const tupleJSON = `[{"name":"salt","type":"uint256"},{"name":"maker","type":"address"},{"name":"signer","type":"address"},
	{"name":"tokenId","type":"uint256"},{"name":"makerAmount","type":"uint256"},{"name":"takerAmount","type":"uint256"},
	{"name":"side","type":"uint8"},{"name":"signatureType","type":"uint8"},{"name":"timestamp","type":"uint256"},
	{"name":"metadata","type":"bytes32"},{"name":"builder","type":"bytes32"},{"name":"signature","type":"bytes"}]`

func mustABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic(err)
	}

	return a
}

// Match is one decoded real match tx.
type Match struct {
	Exchange common.Address
	Block    uint64
	TxHash   common.Hash
	GasUsed  uint64
	GasLimit uint64
	Input    []byte
	Taker    Order
	Makers   []Order
	args     []interface{} // decoded args, for re-encoding with new orders
}

var (
	selMatchV3 = abiV3.Methods["matchOrders"].ID
	selMatchV2 = abiV2.Methods["matchOrders"].ID
)

func decodeMatch(to common.Address, input []byte) (*Match, error) {
	if len(input) < 4 {
		return nil, errors.New("short input")
	}

	var (
		m    abi.Method
		tIdx int
	)

	switch {
	case to == exV3 && bytes.Equal(input[:4], selMatchV3):
		m, tIdx = abiV3.Methods["matchOrders"], 0
	case (to == ctfV2 || to == negRiskV2) && bytes.Equal(input[:4], selMatchV2):
		m, tIdx = abiV2.Methods["matchOrders"], 1
	default:
		return nil, errors.New("not a plain matchOrders")
	}

	args, err := m.Inputs.Unpack(input[4:])
	if err != nil {
		return nil, err
	}

	mt := &Match{Exchange: to, Input: input, args: args}
	if err := copyOrder(args[tIdx], &mt.Taker); err != nil {
		return nil, err
	}

	var makers []Order
	if err := copyOrders(args[tIdx+1], &makers); err != nil {
		return nil, err
	}
	mt.Makers = makers

	return mt, nil
}

// copyOrder converts abi's anonymous struct to Order via the abi Copy helper.
func copyOrder(v interface{}, o *Order) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("order convert: %v", r)
		}
	}()
	*o = *abi.ConvertType(v, new(Order)).(*Order)

	return nil
}

func copyOrders(v interface{}, o *[]Order) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("orders convert: %v", r)
		}
	}()
	*o = *abi.ConvertType(v, new([]Order)).(*[]Order)

	return nil
}

// structHash is hashStruct(Order) without the signature field.
func (o *Order) structHash() common.Hash {
	enc := make([]byte, 0, 32*12)
	enc = append(enc, orderTypeHash[:]...)
	enc = append(enc, common.BigToHash(o.Salt).Bytes()...)
	enc = append(enc, common.LeftPadBytes(o.Maker[:], 32)...)
	enc = append(enc, common.LeftPadBytes(o.Signer[:], 32)...)
	enc = append(enc, common.BigToHash(o.TokenId).Bytes()...)
	enc = append(enc, common.BigToHash(o.MakerAmount).Bytes()...)
	enc = append(enc, common.BigToHash(o.TakerAmount).Bytes()...)
	enc = append(enc, common.LeftPadBytes([]byte{o.Side}, 32)...)
	enc = append(enc, common.LeftPadBytes([]byte{o.SignatureType}, 32)...)
	enc = append(enc, common.BigToHash(o.Timestamp).Bytes()...)
	enc = append(enc, o.Metadata[:]...)
	enc = append(enc, o.Builder[:]...)

	return crypto.Keccak256Hash(enc)
}

func domainSeparator(name, version string, chainID *big.Int, verifying common.Address) common.Hash {
	return crypto.Keccak256Hash(
		domainType[:],
		crypto.Keccak256([]byte(name)),
		crypto.Keccak256([]byte(version)),
		common.BigToHash(chainID).Bytes(),
		common.LeftPadBytes(verifying[:], 32),
	)
}

func eip712(domain, structHash common.Hash) common.Hash {
	return crypto.Keccak256Hash([]byte{0x19, 0x01}, domain[:], structHash[:])
}

// sig1271Parts splits an ERC-7739 nested signature:
// ecdsa(65) ‖ appDomainSep(32) ‖ contents(32) ‖ contentsDescr ‖ uint16(len(contentsDescr)).
type sig1271Parts struct {
	ECDSA     []byte
	AppDomain common.Hash
	Contents  common.Hash
	Descr     string
}

// ERC-6492 wrapper: abi.encode(factory, <word>, innerSig) ‖ magic. The third
// head word is the offset of the inner signature in both the standard
// (address,bytes,bytes) and the (address,uint256,bytes) layouts seen on
// mainnet, so the inner signature is read through it and replaced in place.
var magic6492 = common.FromHex("0x6492649264926492649264926492649264926492649264926492649264926492")

// unwrap6492 returns the inner signature and a function that puts a new inner
// signature of the same length back into a copy of the wrapper. Plain
// signatures pass through.
func unwrap6492(sig []byte) ([]byte, func([]byte) []byte, error) {
	if len(sig) < 32 || !bytes.Equal(sig[len(sig)-32:], magic6492) {
		return sig, func(in []byte) []byte { return in }, nil
	}

	body := sig[:len(sig)-32]
	if len(body) < 96 {
		return nil, nil, errors.New("6492 body too short")
	}

	off := new(big.Int).SetBytes(body[64:96])
	if !off.IsUint64() || off.Uint64()+32 > uint64(len(body)) {
		return nil, nil, errors.New("6492 bad offset")
	}

	o := int(off.Uint64())
	n := new(big.Int).SetBytes(body[o : o+32])
	if !n.IsUint64() || uint64(o+32)+n.Uint64() > uint64(len(body)) {
		return nil, nil, errors.New("6492 bad length")
	}

	start, end := o+32, o+32+int(n.Uint64())
	inner := body[start:end]
	wrap := func(in []byte) []byte {
		if len(in) != end-start {
			panic("6492 rewrap: inner length changed")
		}

		out := append([]byte(nil), sig...)
		copy(out[start:end], in)

		return out
	}

	return inner, wrap, nil
}

func parse1271(sig []byte) (sig1271Parts, error) {
	sig, _, err := unwrap6492(sig)
	if err != nil {
		return sig1271Parts{}, err
	}

	if len(sig) < 65+64+2 {
		return sig1271Parts{}, fmt.Errorf("1271 sig too short: %d", len(sig))
	}

	n := int(binary.BigEndian.Uint16(sig[len(sig)-2:]))
	if 65+64+n+2 != len(sig) {
		return sig1271Parts{}, fmt.Errorf("1271 sig layout: len %d descr %d", len(sig), n)
	}

	return sig1271Parts{
		ECDSA:     sig[:65],
		AppDomain: common.BytesToHash(sig[65:97]),
		Contents:  common.BytesToHash(sig[97:129]),
		Descr:     string(sig[129 : 129+n]),
	}, nil
}

// typedDataSignDigest is what the deposit wallet hands to ecrecover for a
// nested (7739) signature over `contents`.
func typedDataSignDigest(p sig1271Parts, contents common.Hash, chainID *big.Int, wallet common.Address) common.Hash {
	typ := crypto.Keccak256Hash([]byte("TypedDataSign(Order contents,string name,string version,uint256 chainId,address verifyingContract,bytes32 salt)" + p.Descr))
	s := crypto.Keccak256Hash(
		typ[:], contents[:],
		crypto.Keccak256([]byte("DepositWallet")), crypto.Keccak256([]byte("1")),
		common.BigToHash(chainID).Bytes(), common.LeftPadBytes(wallet[:], 32), make([]byte, 32),
	)

	return crypto.Keccak256Hash([]byte{0x19, 0x01}, p.AppDomain[:], s[:])
}

// recover returns the signer of a 65-byte r‖s‖v signature over digest.
func recoverAddr(digest common.Hash, sig []byte) (common.Address, error) {
	if len(sig) != 65 {
		return common.Address{}, fmt.Errorf("sig len %d", len(sig))
	}

	s := append([]byte(nil), sig...)
	if s[64] >= 27 {
		s[64] -= 27
	}

	pub, err := crypto.SigToPub(digest[:], s)
	if err != nil {
		return common.Address{}, err
	}

	return crypto.PubkeyToAddress(*pub), nil
}
