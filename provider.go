// Package openstack is a fleeting plugin for OpenStack.
package openstack

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/radome-io/fleeting-plugin-openstack/internal/cloud"
)

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

// deletionRetryInterval spaces out retries of a failed deletion.
const deletionRetryInterval = time.Minute

// maxSize is reported to the runner, which refuses a max_instances above it.
const maxSize = 1000

// maxCreatedPerIncrease bounds a scale-up, and so the servers Nova is asked
// for at once: fleeting neither updates the group nor deletes servers while
// Increase runs, and asks again for the rest.
const maxCreatedPerIncrease = 5

// InstanceGroup is a group of OpenStack servers, configured by its Config.
type InstanceGroup struct {
	Config

	// Tests replace connect and newKey.
	connect func(context.Context, cloud.Options) (cloud.Client, error)
	newKey  func() (sshKey, error)

	log              hclog.Logger
	client           cloud.Client
	settings         provider.Settings
	flavorID         string
	networkIDs       []string
	addressNetwork   string // address_network's name, the key Nova lists addresses under
	securityGroupIDs []string
	serverGroupID    string
	addressVersion   int
	buildTimeout     time.Duration
	userData         string
	backoff          backoff
	keys             keys // unless the credentials are static

	// Fleeting may overlap Update with its shutdown.
	updateMu  sync.Mutex
	deletions map[string]time.Time // last deletion request, by broken server

	imagesMu sync.Mutex
	images   map[string]cloud.Image
}

// Init validates the configuration, checks that the flavor, networks, security
// groups, server group, key pair and image exist, and that address_network is
// one of the networks.
func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	if g.connect == nil {
		g.connect = cloud.New
	}
	if g.newKey == nil {
		g.newKey = newSSHKey
	}

	parsed, err := g.validate()
	if err != nil {
		return provider.ProviderInfo{}, fmt.Errorf("plugin_config: %w", err)
	}
	if !settings.UseStaticCredentials {
		if err := checkProvisioning(settings, g.Server.KeyName); err != nil {
			return provider.ProviderInfo{}, err
		}
	}

	userData, err := g.Server.readUserData()
	if err != nil {
		return provider.ProviderInfo{}, err
	}

	client, err := g.connect(ctx, cloud.Options{
		Cloud:        g.Cloud,
		CloudsConfig: g.CloudsConfig,
		VolumeTypes:  g.Server.VolumeType != "",
	})
	if err != nil {
		return provider.ProviderInfo{}, err
	}

	flavorID, err := client.FindFlavor(ctx, g.Server.Flavor)
	if err != nil {
		return provider.ProviderInfo{}, fmt.Errorf("server.flavor: %w", err)
	}

	networkIDs := make([]string, len(g.Server.Networks))
	var addressNetwork string
	for i, ref := range g.Server.Networks {
		network, err := client.FindNetwork(ctx, ref)
		if err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("server.networks: %w", err)
		}
		networkIDs[i] = network.ID
		if g.AddressNetwork == network.ID || g.AddressNetwork == network.Name {
			addressNetwork = network.Name
		}
	}
	if g.AddressNetwork != "" && addressNetwork == "" {
		return provider.ProviderInfo{}, fmt.Errorf("address_network %q must be one of server.networks", g.AddressNetwork)
	}

	securityGroupIDs := make([]string, len(g.Server.SecurityGroups))
	for i, ref := range g.Server.SecurityGroups {
		securityGroupIDs[i], err = client.FindSecurityGroup(ctx, ref)
		if err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("server.security_groups: %w", err)
		}
	}

	var serverGroupID string
	if g.Server.ServerGroup != "" {
		serverGroupID, err = client.FindServerGroup(ctx, g.Server.ServerGroup)
		if err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("server.server_group: %w", err)
		}
	}

	if g.Server.KeyName != "" {
		if err := client.CheckKeyPair(ctx, g.Server.KeyName); err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("server.key_name: %w", err)
		}
	}

	image, err := client.FindImage(ctx, g.Server.Image)
	if err != nil {
		return provider.ProviderInfo{}, fmt.Errorf("server.image: %w", err)
	}
	// Checked here, as the image's os_type may make WinRM the default.
	if !settings.UseStaticCredentials {
		if err := checkProtocol(protocol(settings.Protocol, cmp.Or(settings.OS, image.OSType))); err != nil {
			return provider.ProviderInfo{}, fmt.Errorf("connector_config: %w", err)
		}
	}

	g.client = client
	g.settings = settings
	g.userData = userData
	g.flavorID = flavorID
	g.networkIDs = networkIDs
	g.addressNetwork = addressNetwork
	g.securityGroupIDs = securityGroupIDs
	g.serverGroupID = serverGroupID
	g.addressVersion = parsed.addressVersion
	g.buildTimeout = parsed.buildTimeout
	g.deletions = make(map[string]time.Time)
	g.images = make(map[string]cloud.Image)
	g.log = log.With("cloud", g.Cloud, "region", client.Region(), "group", g.Name)

	return provider.ProviderInfo{
		ID:      path.Join("openstack", client.Region(), g.Name),
		MaxSize: maxSize,
	}, nil
}

// Update reports the state of each server, and deletes broken ones.
func (g *InstanceGroup) Update(ctx context.Context, update func(id string, state provider.State)) error {
	g.updateMu.Lock()
	defer g.updateMu.Unlock()

	servers, err := g.client.ListServers(ctx, g.tag())
	if err != nil {
		return err
	}

	now := time.Now()
	listed := make(map[string]provider.State, len(servers))
	broken := make(map[string]string)

	for _, s := range servers {
		state, reason := classify(s, now, g.buildTimeout)
		listed[s.ID] = state

		switch {
		case reason != "":
			broken[s.ID] = reason
			g.deleteBroken(ctx, s, reason, now)
		case state == provider.StateRunning:
			g.backoff.running(s.ID)
		}

		update(s.ID, state)
	}

	if failures, pause, reason := g.backoff.failed(broken, now); pause > 0 {
		g.logPause(failures, pause, reason)
	}
	g.backoff.listed(listed)
	g.keys.listed(listed)

	for id := range g.deletions {
		if _, ok := listed[id]; !ok {
			delete(g.deletions, id)
		}
	}

	return nil
}

// Increase creates up to n servers at once, at most maxCreatedPerIncrease and
// fewer during a backoff, and returns how many it created. It returns an error
// only when it created none: fleeting drops the result of a failed gRPC call.
func (g *InstanceGroup) Increase(ctx context.Context, n int) (int, error) {
	allowed, pause := g.backoff.allowed(min(n, maxCreatedPerIncrease), time.Now())
	switch {
	case pause > 0:
		g.log.Debug("scale-up paused", "remaining", pause.String())

		return 0, nil
	case allowed == 0:
		g.log.Debug("scale-up waits for the last server created to come up")

		return 0, nil
	}

	created, err := g.create(ctx, allowed)
	switch {
	case err == nil:
		return created, nil
	case created > 0:
		g.log.Error("scale-up created fewer servers than requested", "requested", allowed, "created", created, "err", err)

		return created, nil
	case ctx.Err() != nil:
		// Shutting down: not a failure of the cloud.
		return 0, err
	default:
		// Start the pause after the retries.
		failures, pause := g.backoff.creationFailed(time.Now())
		g.logPause(failures, pause, err.Error())

		return 0, err
	}
}

// create creates n servers at once, and returns how many it created and why
// the others failed.
func (g *InstanceGroup) create(ctx context.Context, n int) (int, error) {
	image, err := g.client.FindImage(ctx, g.Server.Image)
	if err != nil {
		return 0, fmt.Errorf("server.image: %w", err)
	}
	g.rememberImage(image.ID, image)

	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range errs {
		// Nova takes a second or more to accept a server, longer with a key
		// pair to import and delete: in parallel, a scale-up takes as long as
		// one creation.
		wg.Go(func() { errs[i] = g.createServer(ctx, image.ID) })
	}
	wg.Wait()

	created := 0
	for _, err := range errs {
		if err == nil {
			created++
		}
	}

	return created, errors.Join(errs...)
}

// createServer creates a server. Unless the credentials are static, the server
// gets a key of its own, through a key pair deleted once the server is
// created: Nova keeps a copy of the public key with the server.
func (g *InstanceGroup) createServer(ctx context.Context, imageID string) error {
	req := cloud.CreateRequest{
		Name:             g.serverName(),
		FlavorID:         g.flavorID,
		ImageID:          imageID,
		VolumeSize:       g.Server.VolumeSize,
		VolumeType:       g.Server.VolumeType,
		NetworkIDs:       g.networkIDs,
		SecurityGroupIDs: g.securityGroupIDs,
		KeyName:          g.Server.KeyName,
		UserData:         g.userData,
		ConfigDrive:      g.Server.ConfigDrive,
		Metadata:         g.Server.Metadata,
		Tags:             append([]string{g.tag()}, g.Server.Tags...),
		AvailabilityZone: g.Server.AvailabilityZone,
		ServerGroupID:    g.serverGroupID,
	}

	var key sshKey
	if !g.settings.UseStaticCredentials {
		var err error
		if key, err = g.newKey(); err != nil {
			return err
		}
		// Also when the import fails after Nova created the key pair, and
		// when the runner cancels the scale-up as it stops.
		defer g.deleteKeyPair(context.WithoutCancel(ctx), req.Name)
		if err := g.client.ImportKeyPair(ctx, req.Name, key.public); err != nil {
			return err
		}
		req.KeyName = req.Name
	}

	id, err := g.client.CreateServer(ctx, req)
	if err != nil {
		return err
	}

	if key.private != nil {
		g.keys.add(id, key.private)
	}
	g.log.Info("server requested", "id", id, "name", req.Name, "image", imageID)
	g.backoff.created(id)

	return nil
}

// deleteKeyPair deletes the key pair of a new server.
func (g *InstanceGroup) deleteKeyPair(ctx context.Context, name string) {
	if err := g.client.DeleteKeyPair(ctx, name); err != nil {
		g.log.Error("deleting a key pair failed: delete it by hand if it exists", "key_pair", name, "err", err)
	}
}

// Decrease deletes servers, stopping at the first failure, and returns those
// it deleted. Like Increase, it returns an error only when it deleted none.
func (g *InstanceGroup) Decrease(ctx context.Context, ids []string) ([]string, error) {
	var succeeded []string

	for _, id := range ids {
		if err := g.client.DeleteServer(ctx, id); err != nil {
			if len(succeeded) == 0 {
				return nil, err
			}

			g.log.Error("scale-down deleted fewer servers than requested",
				"requested", len(ids), "deleted", len(succeeded), "err", err)

			return succeeded, nil
		}

		g.log.Info("server deletion requested", "id", id)
		succeeded = append(succeeded, id)
	}

	return succeeded, nil
}

// ConnectInfo returns how to reach a running server.
func (g *InstanceGroup) ConnectInfo(ctx context.Context, id string) (provider.ConnectInfo, error) {
	s, err := g.client.GetServer(ctx, id)
	if err != nil {
		return provider.ConnectInfo{}, err
	}
	if !healthy(s) {
		return provider.ConnectInfo{}, fmt.Errorf("server %s is not running: %s", id, describe(s))
	}

	internal, external, err := addresses(s, g.addressNetwork, g.addressVersion)
	if err != nil {
		return provider.ConnectInfo{}, err
	}

	info := provider.ConnectInfo{
		ConnectorConfig: g.settings.ConnectorConfig,
		ID:              id,
		InternalAddr:    internal,
		ExternalAddr:    external,
	}
	if info.OS == "" || info.Arch == "" {
		osName, arch, err := g.platform(ctx, s.ImageID)
		if err != nil {
			return provider.ConnectInfo{}, err
		}
		info.OS = cmp.Or(info.OS, osName)
		info.Arch = cmp.Or(info.Arch, arch)
	}

	info.Protocol = protocol(info.Protocol, info.OS)

	if !info.UseStaticCredentials {
		// A Windows image may have replaced the one Init checked.
		if err := checkProtocol(info.Protocol); err != nil {
			return provider.ConnectInfo{}, fmt.Errorf("server %s: %w", id, err)
		}

		key, ok := g.keys.get(id)
		if !ok {
			return provider.ConnectInfo{}, fmt.Errorf("server %s has no key: the plugin did not create it, or restarted since", id)
		}
		info.Key = key
	}

	return info, nil
}

// Heartbeat fails for a server that is gone or not running. API errors are
// only logged.
func (g *InstanceGroup) Heartbeat(ctx context.Context, id string) error {
	s, err := g.client.GetServer(ctx, id)
	if errors.Is(err, cloud.ErrNotFound) {
		return fmt.Errorf("%w: server %s no longer exists", provider.ErrInstanceUnhealthy, id)
	}
	if err != nil {
		g.log.Error("heartbeat could not read the server", "id", id, "err", err)

		return nil
	}

	if !healthy(s) {
		return fmt.Errorf("%w: server %s is not running: %s", provider.ErrInstanceUnhealthy, id, describe(s))
	}

	return nil
}

// Suspend is not supported.
func (*InstanceGroup) Suspend(context.Context, []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Resume is not supported.
func (*InstanceGroup) Resume(context.Context, []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Shutdown does nothing.
func (*InstanceGroup) Shutdown(context.Context) error {
	return nil
}

// deleteBroken deletes a broken server, at most once per
// deletionRetryInterval.
func (g *InstanceGroup) deleteBroken(ctx context.Context, s cloud.Server, reason string, now time.Time) {
	if last, ok := g.deletions[s.ID]; ok && now.Sub(last) < deletionRetryInterval {
		return
	}
	g.deletions[s.ID] = now

	g.log.Warn("deleting a broken server", "id", s.ID, "name", s.Name, "reason", reason)
	if err := g.client.DeleteServer(ctx, s.ID); err != nil {
		g.log.Error("deleting a broken server failed", "id", s.ID, "name", s.Name, "err", err)
	}
}

// logPause logs a pause. Durations are logged as strings: under fleeting, the
// plugin logs in JSON, where a time.Duration is a number of nanoseconds.
func (g *InstanceGroup) logPause(failures int, pause time.Duration, reason string) {
	g.log.Warn("pausing scale-ups: new servers fail to come up",
		"failures_in_a_row", failures, "pause", pause.String(), "reason", reason)
}

func (g *InstanceGroup) serverName() string {
	return g.Name + "-" + strings.ToLower(rand.Text()[:8])
}

// rememberImage caches an image under the image ID a server lists: its own, or
// none for a volume-backed server.
func (g *InstanceGroup) rememberImage(id string, image cloud.Image) {
	g.imagesMu.Lock()
	defer g.imagesMu.Unlock()

	g.images[id] = image
}

// platform returns the OS and architecture of a server's image, or linux on
// amd64 when the image is gone. A volume-backed server lists no image:
// server.image stands for it. Other errors are returned: the runner caches the
// result.
func (g *InstanceGroup) platform(ctx context.Context, imageID string) (osName, arch string, err error) {
	g.imagesMu.Lock()
	image, known := g.images[imageID]
	g.imagesMu.Unlock()

	if !known {
		ref, lookup := imageID, g.client.GetImage
		if imageID == "" {
			ref, lookup = g.Server.Image, g.client.FindImage
		}

		found, err := lookup(ctx, ref)
		switch {
		case err == nil:
			image = found
			g.rememberImage(imageID, found)
		case !errors.Is(err, cloud.ErrNotFound):
			return "", "", fmt.Errorf("read the platform of image %s: %w", ref, err)
		}
	}

	return cmp.Or(image.OSType, "linux"), goArch(image.Architecture), nil
}

// goArch maps a Glance architecture to a Go one.
func goArch(architecture string) string {
	switch architecture {
	case "", "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "i686", "i386":
		return "386"
	case "armv7l", "armv6l":
		return "arm"
	default:
		return architecture
	}
}

// protocol returns the protocol set in connector_config, or else WinRM for
// Windows and SSH for other systems.
func protocol(set provider.Protocol, osName string) provider.Protocol {
	switch {
	case set != "":
		return set
	case osName == "windows":
		return provider.ProtocolWinRM
	default:
		return provider.ProtocolSSH
	}
}
