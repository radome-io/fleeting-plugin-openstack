package openstack

import (
	"cmp"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

func TestNewSSHKey(t *testing.T) {
	tests := []struct {
		keyType string
		private crypto.PrivateKey // of the type generated
	}{
		{keyType: "", private: &rsa.PrivateKey{}},
		{keyType: "rsa", private: &rsa.PrivateKey{}},
		{keyType: "ed25519", private: ed25519.PrivateKey{}},
	}

	for _, tt := range tests {
		t.Run(cmp.Or(tt.keyType, "default"), func(t *testing.T) {
			key, err := newSSHKey(tt.keyType)
			require.NoError(t, err)

			block, rest := pem.Decode(key.private)
			require.NotNil(t, block)
			assert.Empty(t, rest)
			assert.Equal(t, "PRIVATE KEY", block.Type)

			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			require.NoError(t, err)
			require.IsType(t, tt.private, parsed)
			if private, ok := parsed.(*rsa.PrivateKey); ok {
				assert.Equal(t, rsaBits, private.N.BitLen())
			}

			public, err := authorizedKey(parsed.(crypto.Signer).Public())
			require.NoError(t, err)
			assert.Equal(t, public, key.public, "the public key is the private key's")
		})
	}
}

func TestAuthorizedKey(t *testing.T) {
	tests := []struct {
		name   string
		public string // PEM
		line   string // as OpenSSH writes it
	}{
		{
			// From ssh-keygen -t rsa -b 1024, exported with ssh-keygen -e -m PKCS8.
			name: "rsa",
			public: `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQCxZHnPYc4qpP3KHMMClREHq8fm
SvYxHEnWF25WLWo5M1P8PbOPMV5BSPS4Rsk6p1kqYeeGIf35yTja1yTz6A0yomXP
vtDh8Ry8STt/2DIZFajE8Ja5AHIn9M26K7CWLSBluKtJ5+klqCp/ZO3ILbjqAyNM
EGE6oG3rX8ybTxX9EwIDAQAB
-----END PUBLIC KEY-----`,
			line: "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAAAgQCxZHnPYc4qpP3KHMMClREHq8fmSvYxHEnWF25WLWo5M1P8PbOPMV5BSPS4Rsk6" +
				"p1kqYeeGIf35yTja1yTz6A0yomXPvtDh8Ry8STt/2DIZFajE8Ja5AHIn9M26K7CWLSBluKtJ5+klqCp/ZO3ILbjqAyNMEGE6oG3rX8ybTxX9Ew==",
		},
		{
			// From openssl genpkey -algorithm ed25519, exported with openssl pkey
			// -pubout, and the line of ssh-keygen -y.
			name: "ed25519",
			public: `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEARtTF2QWdFudctIqQAiGVUlSwdTuc9fyGbI55ctTv274=
-----END PUBLIC KEY-----`,
			line: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEbUxdkFnRbnXLSKkAIhlVJUsHU7nPX8hmyOeXLU79u+",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, _ := pem.Decode([]byte(tt.public))
			require.NotNil(t, block)
			key, err := x509.ParsePKIXPublicKey(block.Bytes)
			require.NoError(t, err)

			line, err := authorizedKey(key)

			require.NoError(t, err)
			assert.Equal(t, tt.line, line)
		})
	}
}

func TestOtherKeyTypesAreRefused(t *testing.T) {
	_, err := newSSHKey("ecdsa")
	require.EqualError(t, err, `generate an SSH key: unknown type "ecdsa"`)

	_, err = authorizedKey(&ecdsa.PublicKey{})
	require.EqualError(t, err, "encode the SSH key: unsupported *ecdsa.PublicKey")
}

func TestKeysForgetServersMissingFromListingsInARow(t *testing.T) {
	var k keys
	k.add("a", []byte("key a"))
	listed := map[string]provider.State{"a": provider.StateRunning}
	missing := map[string]provider.State{}

	for range maxKeyMisses - 1 {
		k.listed(missing)
	}
	k.listed(listed)
	for range maxKeyMisses - 1 {
		k.listed(missing)
	}

	key, ok := k.get("a")
	require.True(t, ok, "only misses in a row count")
	assert.Equal(t, []byte("key a"), key)

	k.listed(missing)
	_, ok = k.get("a")
	assert.False(t, ok)
}
