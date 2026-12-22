package talk

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
)

// The part of WebAuthn Level 3 that is needed for passkeys of one person: user verification
// always, no attestation (§7.1 and §7.2 of the standard).

const (
	flagPresent  = 0x01
	flagVerified = 0x04
	flagSyncable = 0x08
	flagAttested = 0x40
	flagExtended = 0x80
)

var (
	b64 = base64.RawURLEncoding

	// CTAP2 prescribes one encoding of a key. Comparing with it takes the place of a CBOR parser.
	// ES256: {1: 2, 3: -7, -1: 1, -2: x, -3: y}
	coseBeforeX = []byte{0xA5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}
	coseBeforeY = []byte{0x22, 0x58, 0x20}
	// RS256 with 2048 bits, which is all that many TPMs offer to Windows Hello: {1: 3, 3: -257, -1: n, -2: 65537}
	coseBeforeN = []byte{0xA4, 0x01, 0x03, 0x03, 0x39, 0x01, 0x00, 0x20, 0x59, 0x01, 0x00}
	coseAfterN  = []byte{0x21, 0x43, 0x01, 0x00, 0x01}

	errPasskey = errors.New("パスキーを確認できませんでした")
)

type relyingParty struct {
	ID     string
	Origin string // with the port: the public gateway shares the host name
}

type credential struct {
	id, pub []byte // pub is in PKIX form
	count   uint32
	synced  bool
}

func newRP(origin string) (relyingParty, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || origin != u.Scheme+"://"+u.Host ||
		(u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "localhost")) {
		return relyingParty{}, fmt.Errorf("the origin must look like https://host:port, got %q", origin)
	}
	return relyingParty{ID: u.Hostname(), Origin: origin}, nil
}

func refuse(why string) error { return fmt.Errorf("%w（%s）", errPasskey, why) }

// check verifies what both ceremonies share and returns what follows the fixed header.
func (rp relyingParty) check(authData, clientData, challenge []byte, typ string) (flags byte, count uint32, rest []byte, err error) {
	var c struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if err := json.Unmarshal(clientData, &c); err != nil {
		return 0, 0, nil, refuse("形式")
	}
	got, err := b64.DecodeString(c.Challenge)
	if err != nil || len(challenge) == 0 || subtle.ConstantTimeCompare(got, challenge) != 1 {
		return 0, 0, nil, refuse("期限切れ")
	}
	if c.Type != typ || c.Origin != rp.Origin || c.CrossOrigin {
		return 0, 0, nil, refuse("別のサイト")
	}
	want := sha256.Sum256([]byte(rp.ID))
	if len(authData) < 37 || !bytes.Equal(authData[:32], want[:]) {
		return 0, 0, nil, refuse("別のサイト")
	}
	flags = authData[32]
	if flags&flagPresent == 0 || flags&flagVerified == 0 {
		return 0, 0, nil, refuse("本人確認なし")
	}
	return flags, binary.BigEndian.Uint32(authData[33:37]), authData[37:], nil
}

func (rp relyingParty) register(authData, clientData, challenge []byte) (credential, error) {
	flags, count, rest, err := rp.check(authData, clientData, challenge, "webauthn.create")
	if err != nil {
		return credential{}, err
	}
	if flags&flagAttested == 0 || len(rest) < 18 {
		return credential{}, refuse("形式")
	}
	n := int(binary.BigEndian.Uint16(rest[16:18]))
	rest = rest[18:]
	if n == 0 || n > 1023 || len(rest) < n {
		return credential{}, refuse("形式")
	}
	id, rest := rest[:n], rest[n:]
	key, rest, err := coseKey(rest)
	if err != nil || (len(rest) > 0 && flags&flagExtended == 0) {
		return credential{}, refuse("対応していない種類")
	}
	pub, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return credential{}, err
	}
	return credential{id: bytes.Clone(id), pub: pub, count: count, synced: flags&flagSyncable != 0}, nil
}

// coseKey reads one of the two known kinds of keys and returns what follows it.
func coseKey(b []byte) (key any, rest []byte, err error) {
	two := func(before, between []byte, a, b2 int, b []byte) (x, y, rest []byte, ok bool) {
		size := len(before) + a + len(between) + b2
		if len(b) < size || !bytes.HasPrefix(b, before) || !bytes.HasPrefix(b[len(before)+a:], between) {
			return nil, nil, nil, false
		}
		return b[len(before) : len(before)+a], b[size-b2 : size], b[size:], true
	}
	if x, y, rest, ok := two(coseBeforeX, coseBeforeY, 32, 32, b); ok {
		k, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
		return k, rest, err
	}
	if n, _, rest, ok := two(coseBeforeN, coseAfterN, 256, 0, b); ok {
		k := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537}
		if k.N.BitLen() != 2048 {
			return nil, nil, errPasskey
		}
		return k, rest, nil
	}
	return nil, nil, errPasskey
}

// assert returns the new signature counter. Comparing it with the old one is up to the store.
func (rp relyingParty) assert(pub, authData, clientData, sig, challenge []byte) (uint32, error) {
	_, count, _, err := rp.check(authData, clientData, challenge, "webauthn.get")
	if err != nil {
		return 0, err
	}
	key, err := x509.ParsePKIXPublicKey(pub)
	if err != nil {
		return 0, err
	}
	client := sha256.Sum256(clientData)
	sum := sha256.Sum256(append(bytes.Clone(authData), client[:]...))
	good := false
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		good = ecdsa.VerifyASN1(k, sum[:], sig)
	case *rsa.PublicKey:
		good = rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) == nil
	}
	if !good {
		return 0, refuse("署名")
	}
	return count, nil
}
