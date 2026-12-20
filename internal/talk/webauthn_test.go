package talk

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"
)

const testOrigin = "https://gw.example.ts.net:8444"

// device is an authenticator in software.
type device struct {
	key    *ecdsa.PrivateKey
	rsa    *rsa.PrivateKey // used instead of key, as Windows Hello does
	id     []byte
	count  uint32
	flags  byte
	rpID   string
	origin string
	typ    string // replaces the type in the client data
	extra  map[string]any
}

func newDevice(t *testing.T) *device {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &device{key: k, id: id, flags: flagPresent | flagVerified, rpID: "gw.example.ts.net", origin: testOrigin}
}

func (d *device) client(typ string, challenge []byte) []byte {
	if d.typ != "" {
		typ = d.typ
	}
	m := map[string]any{"type": typ, "challenge": b64.EncodeToString(challenge), "origin": d.origin}
	for k, v := range d.extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func (d *device) auth(flags byte) []byte {
	rp := sha256.Sum256([]byte(d.rpID))
	return binary.BigEndian.AppendUint32(append(rp[:], flags), d.count)
}

func (d *device) create(challenge []byte) (authData, clientData []byte) {
	a := append(d.auth(d.flags|flagAttested), make([]byte, 16)...)
	a = append(binary.BigEndian.AppendUint16(a, uint16(len(d.id))), d.id...)
	if d.rsa != nil {
		a = append(append(append(a, coseBeforeN...), d.rsa.N.Bytes()...), coseAfterN...)
	} else {
		pub, _ := d.key.PublicKey.Bytes()
		a = append(append(a, coseBeforeX...), pub[1:33]...)
		a = append(append(a, coseBeforeY...), pub[33:]...)
	}
	return a, d.client("webauthn.create", challenge)
}

func (d *device) get(challenge []byte) (authData, clientData, sig []byte) {
	a, c := d.auth(d.flags), d.client("webauthn.get", challenge)
	h := sha256.Sum256(c)
	sum := sha256.Sum256(append(append([]byte{}, a...), h[:]...))
	if d.rsa != nil {
		sig, _ = rsa.SignPKCS1v15(nil, d.rsa, crypto.SHA256, sum[:])
	} else {
		sig, _ = ecdsa.SignASN1(rand.Reader, d.key, sum[:])
	}
	return a, c, sig
}

func TestPasskeyRoundTrip(t *testing.T) {
	rp, err := newRP(testOrigin)
	if err != nil || rp.ID != "gw.example.ts.net" {
		t.Fatal(rp, err)
	}
	hello := newDevice(t)
	if hello.rsa, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*device{newDevice(t), hello} {
		ch := []byte("challenge-1")
		a, c := d.create(ch)
		cred, err := rp.register(a, c, ch)
		if err != nil || string(cred.id) != string(d.id) || cred.synced {
			t.Fatal(cred, err)
		}
		if _, err := rp.register(a[:len(a)-1], c, ch); err == nil {
			t.Error("a cut key was accepted")
		}
		d.count = 7
		a, c, s := d.get(ch)
		if n, err := rp.assert(cred.pub, a, c, s, ch); err != nil || n != 7 {
			t.Fatal(n, err)
		}
		s[len(s)-1] ^= 1
		if _, err := rp.assert(cred.pub, a, c, s, ch); err == nil {
			t.Error("a changed signature was accepted")
		}
	}
}

func TestPasskeyRefusals(t *testing.T) {
	rp, _ := newRP(testOrigin)
	ch := []byte("challenge-1")
	for name, change := range map[string]func(*device){
		"the public gateway on the same host": func(d *device) { d.origin = "https://gw.example.ts.net" },
		"another site":                        func(d *device) { d.rpID = "evil.example" },
		"no user verification":                func(d *device) { d.flags = flagPresent },
		"no user presence":                    func(d *device) { d.flags = flagVerified },
		"the other ceremony":                  func(d *device) { d.typ = "payment.get" },
		"inside a foreign frame":              func(d *device) { d.extra = map[string]any{"crossOrigin": true} },
	} {
		d := newDevice(t)
		a, c := d.create(ch)
		good, err := rp.register(a, c, ch)
		if err != nil {
			t.Fatal(err)
		}
		change(d)
		if a, c := d.create(ch); true {
			if _, err := rp.register(a, c, ch); err == nil {
				t.Errorf("register accepted: %s", name)
			}
		}
		a, c, s := d.get(ch)
		if _, err := rp.assert(good.pub, a, c, s, ch); err == nil {
			t.Errorf("assert accepted: %s", name)
		}
	}

	d := newDevice(t)
	a, c := d.create(ch)
	cred, _ := rp.register(a, c, ch)
	if _, err := rp.register(a, c, []byte("challenge-2")); err == nil {
		t.Error("register accepted an old challenge")
	}
	for i := range len(a) { // every shorter form is refused and none panics
		if _, err := rp.register(a[:i], c, ch); err == nil {
			t.Errorf("accepted %d of %d bytes", i, len(a))
		}
	}
	if _, err := rp.register(append(a, 0), c, ch); err == nil {
		t.Error("accepted trailing bytes")
	}
	ga, gc, gs := d.get(ch)
	if _, err := rp.assert(cred.pub, ga, gc, gs, []byte("challenge-2")); err == nil {
		t.Error("assert accepted an old challenge")
	}
	other := newDevice(t)
	_, _, os := other.get(ch)
	if _, err := rp.assert(cred.pub, ga, gc, os, ch); err == nil {
		t.Error("accepted the signature of another key")
	}
	ga[36]++ // the counter is signed
	if _, err := rp.assert(cred.pub, ga, gc, gs, ch); err == nil {
		t.Error("accepted changed data")
	}
}

func TestOriginMustBeExact(t *testing.T) {
	for _, bad := range []string{"", "http://gw.example", "https://gw.example/", "https://gw.example:8444/x", "https://u@gw.example", "gw.example"} {
		if _, err := newRP(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := newRP("http://localhost:8790"); err != nil {
		t.Errorf("localhost is a secure context for browsers: %v", err)
	}
	if !strings.HasPrefix(testOrigin, "https://") {
		t.Fatal()
	}
}
