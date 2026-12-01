package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
)

type cloudKeyPair struct {
	Private string `json:"privateKey"`
	Public  string `json:"publicKey"`
}

func loadCloudKeyPair(dir string) (cloudKeyPair, error) {
	path := filepath.Join(dir, "cloud-link-ed25519-key-pair.bin")
	read := func() (cloudKeyPair, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return cloudKeyPair{}, err
		}
		var fields map[string]any
		if err = json.Unmarshal(raw, &fields); err != nil {
			return cloudKeyPair{}, err
		}
		private, privOK := fields["privateKey"].(string)
		public, pubOK := fields["publicKey"].(string)
		if !privOK || !pubOK {
			return cloudKeyPair{}, errors.New("could not decode environment signing key pair")
		}
		return cloudKeyPair{private, public}, nil
	}
	pair, err := read()
	if !errors.Is(err, os.ErrNotExist) {
		return pair, err
	}
	private, err := os.ReadFile(filepath.Join(dir, "cloud-link-ed25519-private-key.bin"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return pair, err
	}
	public, err := os.ReadFile(filepath.Join(dir, "cloud-link-ed25519-public-key.bin"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return pair, err
	}
	if private != nil && public != nil {
		pair = cloudKeyPair{string(private), string(public)}
	} else {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return pair, err
		}
		p8, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			return pair, err
		}
		spki, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			return pair, err
		}
		pair = cloudKeyPair{string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8})), string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))}
	}
	raw, err := json.Marshal(pair)
	if err != nil {
		return pair, err
	}
	err = installSecretFile(path, raw)
	if errors.Is(err, os.ErrExist) {
		return read()
	}
	return pair, err
}
