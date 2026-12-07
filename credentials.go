package openstack

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// rsaBits is the size of the RSA keys the plugin generates, ssh-keygen's
// default.
const rsaBits = 3072

// maxKeyMisses is how many listings in a row may miss a server before the
// plugin forgets its key: fleeting forgets the server after as many.
const maxKeyMisses = 6

// sshKey is the key the plugin generates for a server.
type sshKey struct {
	private []byte // PEM, for the runner
	public  string // authorized_keys line, for Nova
}

// newSSHKey generates a key of a key_type.
func newSSHKey(keyType string) (sshKey, error) {
	var key crypto.Signer
	var err error

	switch keyType {
	case "", "rsa":
		key, err = rsa.GenerateKey(rand.Reader, rsaBits)
	case "ed25519":
		_, key, err = ed25519.GenerateKey(rand.Reader)
	default:
		return sshKey{}, fmt.Errorf("generate an SSH key: unknown type %q", keyType)
	}
	if err != nil {
		return sshKey{}, fmt.Errorf("generate an SSH key: %w", err)
	}

	public, err := authorizedKey(key.Public())
	if err != nil {
		return sshKey{}, err
	}

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return sshKey{}, fmt.Errorf("encode the SSH key: %w", err)
	}

	return sshKey{private: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), public: public}, nil
}

// authorizedKey encodes a public key as an authorized_keys line: its type,
// then its wire encoding in base64 (RFC 4253, section 6.6, and RFC 8709,
// section 4).
func authorizedKey(key crypto.PublicKey) (string, error) {
	var keyType string
	var fields [][]byte

	switch key := key.(type) {
	case *rsa.PublicKey:
		keyType, fields = "ssh-rsa", [][]byte{mpint(big.NewInt(int64(key.E))), mpint(key.N)}
	case ed25519.PublicKey:
		keyType, fields = "ssh-ed25519", [][]byte{key}
	default:
		return "", fmt.Errorf("encode the SSH key: unsupported %T", key)
	}

	var wire []byte
	for _, field := range append([][]byte{[]byte(keyType)}, fields...) {
		wire = binary.BigEndian.AppendUint32(wire, uint32(len(field))) //nolint:gosec // a field is a few hundred bytes at most
		wire = append(wire, field...)
	}

	return keyType + " " + base64.StdEncoding.EncodeToString(wire), nil
}

// mpint encodes a positive integer as an SSH mpint, without its length: big
// endian, with a zero byte first when the high bit is set (RFC 4251, section 5).
func mpint(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) > 0 && b[0]&0x80 != 0 {
		return append([]byte{0}, b...)
	}

	return b
}

// checkCredentials fails for settings that do not fit the credentials: static,
// or provisioned by the plugin.
func (c *Config) checkCredentials(settings provider.Settings) error {
	if settings.UseStaticCredentials {
		if c.KeyType != "" {
			return errors.New("plugin_config: key_type needs use_static_credentials = false in connector_config: " +
				"it is the type of the keys the plugin provisions")
		}

		return nil
	}

	var errs []error

	if settings.Username == "" {
		errs = append(errs, errors.New("connector_config: username is required: "+
			"the user the image gives the key pair to, such as ubuntu"))
	}
	if len(settings.Key) > 0 {
		errs = append(errs, errors.New("connector_config: key_path needs use_static_credentials = true"))
	}
	if c.Server.KeyName != "" {
		errs = append(errs, errors.New("plugin_config: server.key_name needs use_static_credentials = true "+
			"in connector_config: the plugin gives each server a key pair of its own"))
	}

	return errors.Join(errs...)
}

// checkProtocol fails for a protocol the plugin cannot provision credentials
// for: any but SSH.
func checkProtocol(p provider.Protocol) error {
	if p == provider.ProtocolSSH {
		return nil
	}

	return fmt.Errorf("the plugin provisions SSH keys, not %s credentials: "+
		`set protocol = "ssh", or use_static_credentials = true`, p)
}

// keys holds the private key of each server the plugin generated one for.
type keys struct {
	mu   sync.Mutex
	byID map[string]*serverKey
}

type serverKey struct {
	private []byte
	misses  int // listings in a row without the server
}

func (k *keys) add(id string, private []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.byID == nil {
		k.byID = make(map[string]*serverKey)
	}
	k.byID[id] = &serverKey{private: private}
}

func (k *keys) get(id string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()

	key, ok := k.byID[id]
	if !ok {
		return nil, false
	}

	return key.private, true
}

// listed forgets the keys of the servers missing from maxKeyMisses listings in
// a row. Waiting for several misses keeps the key of a server a listing left
// out once, as during an outage of a Nova cell.
func (k *keys) listed(states map[string]provider.State) {
	k.mu.Lock()
	defer k.mu.Unlock()

	for id, key := range k.byID {
		if _, ok := states[id]; ok {
			key.misses = 0

			continue
		}

		key.misses++
		if key.misses >= maxKeyMisses {
			delete(k.byID, id)
		}
	}
}
