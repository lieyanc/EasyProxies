package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAssetBindingUnifiedSHA256SUMS(t *testing.T) {
	binA := "easy-proxies-linux-amd64"
	tarA := "easy-proxies-linux-amd64.tar.gz"
	hashA := strings.Repeat("a", 64)
	hashT := strings.Repeat("b", 64)

	manifest := []byte(fmt.Sprintf(`{"assets":{%q:%q,%q:%q}}`, binA, hashA, tarA, hashT))
	sums := []byte(hashA + "  " + binA + "\n" + hashT + "  " + tarA + "\n")

	if err := validateAssetBinding("all", manifest, sums); err != nil {
		t.Fatalf("valid unified SHA256SUMS rejected: %v", err)
	}
	if err := validateAssetBinding(binA, manifest, sums); err != nil {
		t.Fatalf("valid single asset lookup rejected: %v", err)
	}

	for name, body := range map[string][]byte{
		"mismatched hash": []byte(strings.Repeat("c", 64) + "  " + binA + "\n" + hashT + "  " + tarA + "\n"),
		"path prefix":     []byte(hashA + "  dist/" + binA + "\n" + hashT + "  " + tarA + "\n"),
		"duplicate entry": []byte(hashA + "  " + binA + "\n" + hashA + "  " + binA + "\n"),
		"missing entry":   []byte(hashA + "  " + binA + "\n"),
		"extra field":     []byte(hashA + "  " + binA + " extra\n" + hashT + "  " + tarA + "\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateAssetBinding("all", manifest, body); err == nil {
				t.Fatal("invalid SHA256SUMS binding was accepted")
			}
		})
	}
}

func TestValidateReleaseBinding(t *testing.T) {
	stable := []byte(`{"version":"v1.2.3","commit":"abcdef0123456789abcdef0123456789abcdef01","tag":"v1.2.3"}`)
	if err := validateReleaseBinding(stable, "v1.2.3", ""); err != nil {
		t.Fatalf("valid stable manifest rejected: %v", err)
	}
	if err := validateReleaseBinding(stable, "v1.2.4", ""); err == nil {
		t.Fatal("replayed stable manifest accepted")
	}

	dev := []byte(`{"version":"dev-0042-20261228-abcdef0","commit":"abcdef0123456789abcdef0123456789abcdef01","tag":"dev"}`)
	if err := validateReleaseBinding(dev, "dev", "abcdef0123456789abcdef0123456789abcdef01"); err != nil {
		t.Fatalf("valid dev manifest rejected: %v", err)
	}
	if err := validateReleaseBinding(dev, "dev", "bbbbbbb123456789abcdef0123456789abcdef01"); err == nil {
		t.Fatal("mismatched dev commit accepted")
	}
}

func TestVerifyFileOptionalSignatures(t *testing.T) {
	privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	publicKey := privateKey.Public().(ed25519.PublicKey)
	message := []byte("release metadata")
	path := filepath.Join(t.TempDir(), "version.json")
	if err := os.WriteFile(path, message, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := verifyFile(publicKey, path, false); err == nil {
		t.Fatal("strict mode accepted missing signature")
	}
	if err := verifyFile(publicKey, path, true); err != nil {
		t.Fatalf("allow-unsigned rejected missing signature: %v", err)
	}
	if err := verifyFile(nil, path, true); err != nil {
		t.Fatalf("allow-unsigned without pubkey rejected unsigned file: %v", err)
	}

	signature := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(privateKey, message)) + "\n")
	if err := os.WriteFile(path+".sig", signature, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyFile(publicKey, path, true); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := verifyFile(nil, path, true); err == nil {
		t.Fatal("signature present without public key must fail verification")
	}

	if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyFile(publicKey, path, true); err == nil {
		t.Fatal("allow-unsigned accepted tampered file with bad signature")
	}
}
