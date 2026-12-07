// Package fake is an in-memory cloud.Client for tests.
package fake

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/radome-io/fleeting-plugin-openstack/internal/cloud"
)

var _ cloud.Client = (*Client)(nil)

var (
	errQuotaExceeded = errors.New("quota exceeded")
	errLocked        = errors.New("server is locked")
	errKeyPairExists = errors.New("key pair already exists")
)

// Client is an in-memory cloud. Change its fields between calls only.
type Client struct {
	RegionName string

	// What the lookups find, by name.
	Flavors        map[string]string
	Networks       map[string]string
	SecurityGroups map[string]string
	ServerGroups   map[string]string
	Images         map[string]cloud.Image
	KeyPairs       map[string]bool

	// Returned by the matching calls when set.
	ListErr          error
	CreateErr        error
	DeleteErr        error
	GetImageErr      error
	ImportKeyPairErr error
	DeleteKeyPairErr error

	Quota  int             // most servers CreateServer creates, when set
	Locked map[string]bool // servers DeleteServer refuses to delete

	mu             sync.Mutex
	servers        map[string]entry
	created        []cloud.CreateRequest
	deleted        []string
	createAttempts int
	deleteAttempts map[string]int
	nextID         int
	imported       map[string]string // public keys of the key pairs ImportKeyPair created, by name
}

type entry struct {
	server    cloud.Server
	tags      []string
	publicKey string // of the imported key pair the server was created with
}

// Add stores a server carrying the given tags.
func (c *Client) Add(server cloud.Server, tags ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.servers == nil {
		c.servers = make(map[string]entry)
	}
	c.servers[server.ID] = entry{server: server, tags: tags}
}

// Set replaces a stored server, keeping its tags.
func (c *Client) Set(server cloud.Server) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.servers[server.ID]
	if !ok {
		return fmt.Errorf("server %s: %w", server.ID, cloud.ErrNotFound)
	}
	e.server = server
	c.servers[server.ID] = e

	return nil
}

// CreateAttempts counts CreateServer calls.
func (c *Client) CreateAttempts() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.createAttempts
}

// DeleteAttempts counts DeleteServer calls for a server.
func (c *Client) DeleteAttempts(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.deleteAttempts[id]
}

// Created returns the successful create requests.
func (c *Client) Created() []cloud.CreateRequest {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.created)
}

// Deleted returns the IDs of the servers deleted.
func (c *Client) Deleted() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.deleted)
}

// ImportedKeyPairs returns the names of the key pairs ImportKeyPair created
// and DeleteKeyPair did not delete.
func (c *Client) ImportedKeyPairs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Sorted(maps.Keys(c.imported))
}

// PublicKey returns the public key of the imported key pair a server was
// created with.
func (c *Client) PublicKey(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.servers[id].publicKey
}

// Region returns RegionName.
func (c *Client) Region() string {
	return c.RegionName
}

// ListServers returns the servers carrying the tag, by ID.
func (c *Client) ListServers(_ context.Context, tag string) ([]cloud.Server, error) {
	if c.ListErr != nil {
		return nil, c.ListErr
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var result []cloud.Server
	for _, e := range c.servers {
		if slices.Contains(e.tags, tag) {
			result = append(result, e.server)
		}
	}
	slices.SortFunc(result, func(a, b cloud.Server) int { return cmp.Compare(a.ID, b.ID) })

	return result, nil
}

// GetServer returns a server.
func (c *Client) GetServer(_ context.Context, id string) (cloud.Server, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.servers[id]
	if !ok {
		return cloud.Server{}, fmt.Errorf("server %s: %w", id, cloud.ErrNotFound)
	}

	return e.server, nil
}

// CreateServer adds a server in BUILD. Like Nova, it lists no image for a
// server that boots from a volume, and refuses an unknown key pair.
func (c *Client) CreateServer(_ context.Context, req cloud.CreateRequest) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.createAttempts++
	if c.CreateErr != nil {
		return "", c.CreateErr
	}
	if c.Quota > 0 && len(c.servers) >= c.Quota {
		return "", errQuotaExceeded
	}
	publicKey, imported := c.imported[req.KeyName]
	if req.KeyName != "" && !imported && !c.KeyPairs[req.KeyName] {
		return "", fmt.Errorf("key pair %q: %w", req.KeyName, cloud.ErrNotFound)
	}

	c.nextID++
	id := "server-" + strconv.Itoa(c.nextID)
	imageID := req.ImageID
	if req.VolumeSize > 0 {
		imageID = ""
	}

	if c.servers == nil {
		c.servers = make(map[string]entry)
	}
	c.servers[id] = entry{
		server:    cloud.Server{ID: id, Name: req.Name, Status: "BUILD", Created: time.Now(), ImageID: imageID},
		tags:      slices.Clone(req.Tags),
		publicKey: publicKey,
	}
	c.created = append(c.created, req)

	return id, nil
}

// DeleteServer marks a server as being deleted, as Nova does until Reap.
func (c *Client) DeleteServer(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.deleteAttempts == nil {
		c.deleteAttempts = make(map[string]int)
	}
	c.deleteAttempts[id]++
	if c.DeleteErr != nil {
		return c.DeleteErr
	}
	if c.Locked[id] {
		return fmt.Errorf("delete server %s: %w", id, errLocked)
	}

	e, ok := c.servers[id]
	if !ok {
		return nil
	}
	if e.server.TaskState != "deleting" {
		e.server.TaskState = "deleting"
		c.servers[id] = e
		c.deleted = append(c.deleted, id)
	}

	return nil
}

// Reap removes the servers being deleted.
func (c *Client) Reap() {
	c.mu.Lock()
	defer c.mu.Unlock()

	maps.DeleteFunc(c.servers, func(_ string, e entry) bool { return e.server.TaskState == "deleting" })
}

// FindFlavor looks in Flavors.
func (c *Client) FindFlavor(_ context.Context, ref string) (string, error) {
	id, _, err := find("flavor", c.Flavors, ref)

	return id, err
}

// FindNetwork looks in Networks.
func (c *Client) FindNetwork(_ context.Context, ref string) (cloud.Network, error) {
	id, name, err := find("network", c.Networks, ref)

	return cloud.Network{ID: id, Name: name}, err
}

// FindSecurityGroup looks in SecurityGroups.
func (c *Client) FindSecurityGroup(_ context.Context, ref string) (string, error) {
	id, _, err := find("security group", c.SecurityGroups, ref)

	return id, err
}

// FindServerGroup looks in ServerGroups.
func (c *Client) FindServerGroup(_ context.Context, ref string) (string, error) {
	id, _, err := find("server group", c.ServerGroups, ref)

	return id, err
}

// CheckKeyPair looks in KeyPairs.
func (c *Client) CheckKeyPair(_ context.Context, name string) error {
	if !c.KeyPairs[name] {
		return fmt.Errorf("key pair %q: %w", name, cloud.ErrNotFound)
	}

	return nil
}

// ImportKeyPair creates a key pair, refusing a name in use.
func (c *Client) ImportKeyPair(_ context.Context, name, publicKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.ImportKeyPairErr != nil {
		return c.ImportKeyPairErr
	}
	if _, ok := c.imported[name]; ok || c.KeyPairs[name] {
		return fmt.Errorf("import key pair %q: %w", name, errKeyPairExists)
	}

	if c.imported == nil {
		c.imported = make(map[string]string)
	}
	c.imported[name] = publicKey

	return nil
}

// DeleteKeyPair deletes a key pair ImportKeyPair created.
func (c *Client) DeleteKeyPair(_ context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.DeleteKeyPairErr != nil {
		return c.DeleteKeyPairErr
	}
	delete(c.imported, name)

	return nil
}

// FindImage looks in Images.
func (c *Client) FindImage(ctx context.Context, ref string) (cloud.Image, error) {
	if image, ok := c.Images[ref]; ok {
		return image, nil
	}

	return c.GetImage(ctx, ref)
}

// GetImage looks in Images by ID.
func (c *Client) GetImage(_ context.Context, id string) (cloud.Image, error) {
	if c.GetImageErr != nil {
		return cloud.Image{}, c.GetImageErr
	}

	for _, image := range c.Images {
		if image.ID == id {
			return image, nil
		}
	}

	return cloud.Image{}, fmt.Errorf("image %q: %w", id, cloud.ErrNotFound)
}

// find returns the ID and name of the item named or identified by ref.
func find(kind string, byName map[string]string, ref string) (id, name string, err error) {
	if id, ok := byName[ref]; ok {
		return id, ref, nil
	}
	for name, id := range byName {
		if id == ref {
			return id, name, nil
		}
	}

	return "", "", fmt.Errorf("%s %q: %w", kind, ref, cloud.ErrNotFound)
}
