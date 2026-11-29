// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 John-Michael and crossdock contributors

package sign

import (
	"strings"
	"testing"
)

func TestVerify(t *testing.T) {
	k, cfg := writeKey(t, "")
	other, _ := writeKey(t, "")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("abc  file\n")
	armoredSig, err := s.DetachSign(data, true)
	if err != nil {
		t.Fatal(err)
	}
	binarySig, err := s.DetachSign(data, false)
	if err != nil {
		t.Fatal(err)
	}
	pubArmored, err := s.PublicKey(true)
	if err != nil {
		t.Fatal(err)
	}
	pubBinary, err := s.PublicKey(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, kr := range [][]byte{pubArmored, pubBinary} {
		for _, sig := range [][]byte{armoredSig, binarySig} {
			fpr, err := Verify(kr, sig, data)
			if err != nil || fpr != k.Fingerprint {
				t.Errorf("Verify = %q, %v; want %q", fpr, err, k.Fingerprint)
			}
		}
	}
	for name, c := range map[string]struct{ keyring, sig, data []byte }{
		"tampered data": {pubArmored, armoredSig, []byte("abd  file\n")},
		"other key":     {other.Public, armoredSig, data},
		"no signature":  {pubArmored, nil, data},
		"empty keyring": {nil, armoredSig, data},
		"junk keyring":  {[]byte("not a key"), armoredSig, data},
	} {
		if fpr, err := Verify(c.keyring, c.sig, c.data); err == nil {
			t.Errorf("%s: Verify accepted it (%s)", name, fpr)
		}
	}
	if got := NormalizeFingerprint(" 0x" + strings.ToLower(k.Fingerprint[:4]) + " " + k.Fingerprint[4:] + "\n"); got != k.Fingerprint {
		t.Errorf("NormalizeFingerprint = %q, want %q", got, k.Fingerprint)
	}
}
