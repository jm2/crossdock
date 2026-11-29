// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 John-Michael and crossdock contributors

package sign

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// Verify checks a detached signature over data against the public keys in
// keyring. Either may be armored or binary, so crossdock.asc and
// crossdock.gpg both work, as do SHA256SUMS.asc and a binary .sig. It
// returns the signing key's primary fingerprint as upper-case hex, the form
// publish logs and the pages show.
func Verify(keyring, sig, data []byte) (string, error) {
	var el openpgp.EntityList
	var err error
	if armored(keyring) {
		el, err = openpgp.ReadArmoredKeyRing(bytes.NewReader(keyring))
	} else {
		el, err = openpgp.ReadKeyRing(bytes.NewReader(keyring))
	}
	if err != nil {
		return "", fmt.Errorf("reading the keyring: %w", err)
	}
	if len(el) == 0 {
		return "", errors.New("the keyring holds no keys")
	}
	check := openpgp.CheckDetachedSignature
	if armored(sig) {
		check = openpgp.CheckArmoredDetachedSignature
	}
	signer, err := check(el, bytes.NewReader(data), bytes.NewReader(sig), nil)
	if err != nil {
		return "", fmt.Errorf("bad signature: %w", err)
	}
	return fmt.Sprintf("%X", signer.PrimaryKey.Fingerprint), nil
}

// NormalizeFingerprint upper-cases a fingerprint and drops the spaces and
// colons people copy it with, for comparing with Verify's result.
func NormalizeFingerprint(s string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", ":", "", "\t", "").Replace(strings.TrimPrefix(strings.TrimSpace(s), "0x")))
}

func armored(b []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(b), []byte("-----BEGIN PGP "))
}
