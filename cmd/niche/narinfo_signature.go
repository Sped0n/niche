package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type narInfoSigningKey struct {
	name string
	key  ed25519.PublicKey
}

const (
	storeDir     = "/nix/store/"
	nix32Digits  = "0123456789abcdfghijklmnpqrsvwxyz"
	storeHashLen = 32
)

var (
	storeBaseName = regexp.MustCompile(`^[` + nix32Digits + `]{32}-[a-zA-Z0-9+._?=-]{1,211}$`)
	narHashFormat = regexp.MustCompile(`^sha256:[01][` + nix32Digits + `]{51}$`)
)

func parseTrustedPublicKey(value string) (*narInfoSigningKey, error) {
	if value == "" {
		return nil, nil
	}
	name, encoded, found := strings.Cut(value, ":")
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if !found || name == "" || len(strings.Fields(value)) != 1 || strings.TrimSpace(value) != value ||
		err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("NICHE_TRUSTED_PUBLIC_KEY must be one Nix public key (name:base64)")
	}
	return &narInfoSigningKey{name: name, key: ed25519.PublicKey(key)}, nil
}

func (trusted *narInfoSigningKey) verifies(objectKey string, body []byte) bool {
	fingerprint, signatures, err := narInfoFingerprint(objectKey, string(body))
	if err != nil {
		return false
	}
	for _, signature := range signatures {
		name, encoded, _ := strings.Cut(signature, ":")
		if name != trusted.name {
			continue
		}
		decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err == nil && ed25519.Verify(trusted.key, fingerprint, decoded) {
			return true
		}
	}
	return false
}

func narInfoFingerprint(objectKey, document string) ([]byte, []string, error) {
	if !strings.HasSuffix(document, "\n") || strings.ContainsAny(document, "\r\x00") {
		return nil, nil, errors.New("invalid narinfo lines")
	}
	fields := make(map[string]string, 4)
	var signatures []string
	for line := range strings.SplitSeq(strings.TrimSuffix(document, "\n"), "\n") {
		name, value, found := strings.Cut(line, ":")
		if !found || !strings.HasPrefix(value, " ") {
			return nil, nil, errors.New("invalid narinfo field")
		}
		value = value[1:]
		switch name {
		case "StorePath", "NarHash", "NarSize", "References":
			if _, duplicate := fields[name]; duplicate {
				return nil, nil, fmt.Errorf("duplicate narinfo field %s", name)
			}
			fields[name] = value
		case "Sig":
			signatures = append(signatures, value)
		}
	}
	baseName, inStore := strings.CutPrefix(fields["StorePath"], storeDir)
	if !inStore || !storeBaseName.MatchString(baseName) || objectKey != baseName[:storeHashLen]+".narinfo" {
		return nil, nil, errors.New("narinfo StorePath does not match object key")
	}
	narHash := fields["NarHash"]
	narSize, err := strconv.ParseUint(fields["NarSize"], 10, 64)
	if !narHashFormat.MatchString(narHash) || err != nil || narSize == 0 {
		return nil, nil, errors.New("invalid NarHash or NarSize")
	}
	var refs []string
	for ref := range strings.SplitSeq(fields["References"], " ") {
		if ref == "" {
			continue
		}
		if !storeBaseName.MatchString(ref) {
			return nil, nil, errors.New("invalid narinfo reference")
		}
		refs = append(refs, storeDir+ref)
	}
	// Nix fingerprints the uncompressed NAR and a sorted set of full reference paths.
	slices.Sort(refs)
	fingerprint := fmt.Appendf(nil, "1;%s;%s;%d;%s", fields["StorePath"], narHash, narSize, strings.Join(slices.Compact(refs), ","))
	return fingerprint, signatures, nil
}
