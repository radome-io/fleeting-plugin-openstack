package openstack

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

func TestNewSSHKey(t *testing.T) {
	key, err := newSSHKey()
	require.NoError(t, err)

	block, rest := pem.Decode(key.private)
	require.NotNil(t, block)
	assert.Empty(t, rest)
	assert.Equal(t, "PRIVATE KEY", block.Type)

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	private, ok := parsed.(*rsa.PrivateKey)
	require.True(t, ok)
	assert.Equal(t, keyBits, private.N.BitLen())
	assert.Equal(t, authorizedKey(&private.PublicKey), key.public, "the public key is the private key's")
}

func TestAuthorizedKey(t *testing.T) {
	// A key from ssh-keygen -t rsa -b 1024, as ssh-keygen -e -m PEM exports it.
	block, _ := pem.Decode([]byte(`-----BEGIN RSA PUBLIC KEY-----
MIGJAoGBALFkec9hziqk/cocwwKVEQerx+ZK9jEcSdYXblYtajkzU/w9s48xXkFI
9LhGyTqnWSph54Yh/fnJONrXJPPoDTKiZc++0OHxHLxJO3/YMhkVqMTwlrkAcif0
zborsJYtIGW4q0nn6SWoKn9k7cgtuOoDI0wQYTqgbetfzJtPFf0TAgMBAAE=
-----END RSA PUBLIC KEY-----`))
	require.NotNil(t, block)
	key, err := x509.ParsePKCS1PublicKey(block.Bytes)
	require.NoError(t, err)

	assert.Equal(t, "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAAAgQCxZHnPYc4qpP3KHMMClREHq8fmSvYxHEnWF25WLWo5M1P8PbOPMV5BSPS4Rsk6"+
		"p1kqYeeGIf35yTja1yTz6A0yomXPvtDh8Ry8STt/2DIZFajE8Ja5AHIn9M26K7CWLSBluKtJ5+klqCp/ZO3ILbjqAyNMEGE6oG3rX8ybTxX9Ew==",
		authorizedKey(key), "the line of ssh-keygen's .pub file")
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
