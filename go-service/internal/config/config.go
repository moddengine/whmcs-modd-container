package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	Server       Server       `toml:"server"`
	Auth         Auth         `toml:"auth"`
	ZFS          ZFS          `toml:"zfs"`
	State        State        `toml:"state"`
	Caddy        Caddy        `toml:"caddy"`
	Docker       Docker       `toml:"docker"`
	Certificates Certificates `toml:"certificates"`
	Deployment   Deployment   `toml:"deployment"`
	Domains      Domains      `toml:"domains"`
	DNS          DNS          `toml:"dns"`
	GoogleChat   GoogleChat   `toml:"google_chat"`
	Bandwidth    *Bandwidth   `toml:"bandwidth"`
}

type Bandwidth struct {
	LogPath    string `toml:"log_path"`
	SQLitePath string `toml:"sqlite_path"`
	Timezone   string `toml:"timezone"`
}

type Server struct {
	Listen          string        `toml:"listen"`
	RequestTimeout  time.Duration `toml:"-"`
	ShutdownTimeout time.Duration `toml:"-"`
	RequestRaw      string        `toml:"request_timeout"`
	ShutdownRaw     string        `toml:"shutdown_timeout"`
}
type Auth struct {
	BearerTokenFile string `toml:"bearer_token_file"`
}
type ZFS struct {
	DatasetPrefix     string `toml:"dataset_prefix"`
	MountPrefix       string `toml:"mount_prefix"`
	ScratchDataset    string `toml:"scratch_dataset"`
	ScratchMountpoint string `toml:"scratch_mountpoint"`
}
type State struct {
	ServicesDir   string `toml:"services_dir"`
	TombstonesDir string `toml:"tombstones_dir"`
}
type Caddy struct {
	ServiceConfigDir string   `toml:"service_config_dir"`
	SuspensionRoot   string   `toml:"suspension_root"`
	ActiveTemplate   string   `toml:"active_template"`
	ValidateCommand  []string `toml:"validate_command"`
	ReloadCommand    []string `toml:"reload_command"`
}
type Docker struct {
	Network              string        `toml:"network"`
	ImageRepository      string        `toml:"image_repository"`
	Binds                []string      `toml:"binds"`
	Environment          []string      `toml:"environment"`
	PullTimeout          time.Duration `toml:"-"`
	PullTimeoutRaw       string        `toml:"pull_timeout"`
	CertificateMountPath string        `toml:"-"`
	ScratchMountpoint    string        `toml:"-"`
}
type Certificates struct {
	RootCertificate         string `toml:"root_certificate"`
	IntermediateCertificate string `toml:"intermediate_certificate"`
	IntermediateKey         string `toml:"intermediate_key"`
	MountPath               string `toml:"mount_path"`
}
type Deployment struct {
	HealthPath         string        `toml:"health_path"`
	HealthAttempts     int           `toml:"health_attempts"`
	HealthInitialDelay time.Duration `toml:"-"`
	HealthBackoff      time.Duration `toml:"-"`
	TrafficDrain       time.Duration `toml:"-"`
	Socket             string        `toml:"socket"`
	HealthInitialRaw   string        `toml:"health_initial_delay"`
	HealthBackoffRaw   string        `toml:"health_backoff_increment"`
	TrafficDrainRaw    string        `toml:"traffic_drain"`
}
type Domains struct {
	StagingSuffix string `toml:"staging_suffix"`
}
type DNS struct {
	Endpoint string `toml:"endpoint"`
	KeyFile  string `toml:"key_file"`
}
type GoogleChat struct {
	WebhookURLFile string `toml:"webhook_url_file"`
}

func Load(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err = toml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("parse config: %w", err)
	}
	c.Docker.CertificateMountPath = c.Certificates.MountPath
	c.Docker.ScratchMountpoint = c.ZFS.ScratchMountpoint
	if c.Docker.PullTimeoutRaw == "" {
		c.Docker.PullTimeout = 30 * time.Minute
	}
	durations := []struct {
		raw string
		dst *time.Duration
	}{
		{c.Server.RequestRaw, &c.Server.RequestTimeout},
		{c.Server.ShutdownRaw, &c.Server.ShutdownTimeout},
		{c.Deployment.HealthInitialRaw, &c.Deployment.HealthInitialDelay},
		{c.Deployment.HealthBackoffRaw, &c.Deployment.HealthBackoff},
		{c.Deployment.TrafficDrainRaw, &c.Deployment.TrafficDrain},
	}
	if c.Docker.PullTimeoutRaw != "" {
		durations = append(durations, struct {
			raw string
			dst *time.Duration
		}{c.Docker.PullTimeoutRaw, &c.Docker.PullTimeout})
	}
	for _, item := range durations {
		if *item.dst, err = time.ParseDuration(item.raw); err != nil {
			return c, fmt.Errorf("invalid duration %q: %w", item.raw, err)
		}
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	if b := c.Bandwidth; b != nil {
		if !filepath.IsAbs(b.LogPath) || filepath.Ext(b.LogPath) != ".log" || !filepath.IsAbs(b.SQLitePath) || b.LogPath == b.SQLitePath {
			return errors.New("bandwidth requires an absolute .log path and a distinct absolute SQLite path")
		}
		if _, err := time.LoadLocation(b.Timezone); b.Timezone == "" || b.Timezone == "Local" || err != nil {
			return errors.New("bandwidth.timezone must be an explicit IANA timezone")
		}
	}
	if _, _, err := net.SplitHostPort(c.Server.Listen); err != nil {
		return fmt.Errorf("invalid server.listen: %w", err)
	}
	if c.Server.RequestTimeout <= 0 || c.Server.ShutdownTimeout <= 0 {
		return errors.New("server timeouts must be positive")
	}
	if c.ZFS.DatasetPrefix == "" || strings.HasPrefix(c.ZFS.DatasetPrefix, "/") || strings.Contains(c.ZFS.DatasetPrefix, "..") {
		return errors.New("zfs.dataset_prefix must be a safe dataset name")
	}
	if c.ZFS.ScratchDataset == "" || strings.HasPrefix(c.ZFS.ScratchDataset, "/") || strings.Contains(c.ZFS.ScratchDataset, "..") {
		return errors.New("zfs.scratch_dataset must be a safe dataset name")
	}
	if c.ZFS.ScratchDataset == c.ZFS.DatasetPrefix {
		return errors.New("zfs.scratch_dataset must differ from zfs.dataset_prefix")
	}
	if c.ZFS.ScratchMountpoint == c.ZFS.MountPrefix {
		return errors.New("zfs.scratch_mountpoint must differ from zfs.mount_prefix")
	}
	for name, path := range map[string]string{
		"zfs.mount_prefix": c.ZFS.MountPrefix, "zfs.scratch_mountpoint": c.ZFS.ScratchMountpoint, "state.services_dir": c.State.ServicesDir,
		"state.tombstones_dir": c.State.TombstonesDir, "caddy.service_config_dir": c.Caddy.ServiceConfigDir,
		"deployment.socket":                     c.Deployment.Socket,
		"certificates.root_certificate":         c.Certificates.RootCertificate,
		"certificates.intermediate_certificate": c.Certificates.IntermediateCertificate,
		"certificates.intermediate_key":         c.Certificates.IntermediateKey,
		"certificates.mount_path":               c.Certificates.MountPath,
	} {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("%s must be absolute", name)
		}
	}
	if strings.Contains(c.Certificates.MountPath, ":") {
		return errors.New("certificates.mount_path must not contain a colon")
	}
	unknown := strings.NewReplacer("{service_id}", "", "{slot}", "").Replace(c.Deployment.Socket)
	if strings.ContainsAny(unknown, "{}") {
		return errors.New("deployment.socket only supports {service_id} and {slot} placeholders")
	}
	if !strings.Contains(c.Deployment.Socket, "{service_id}") || !strings.Contains(c.Deployment.Socket, "{slot}") {
		return errors.New("deployment.socket must contain {service_id} and {slot}")
	}
	if c.Docker.ImageRepository == "" || c.Docker.Network == "" {
		return errors.New("docker image_repository and network are required")
	}
	if c.Docker.PullTimeout <= 0 {
		return errors.New("docker.pull_timeout must be positive")
	}
	if c.Deployment.HealthAttempts < 1 || c.Deployment.HealthInitialDelay < 0 || c.Deployment.HealthBackoff < 0 || c.Deployment.TrafficDrain < 0 {
		return errors.New("deployment health settings and traffic drain are invalid")
	}
	if c.Domains.StagingSuffix == "" {
		return errors.New("domains.staging_suffix is required")
	}
	if (c.DNS.Endpoint == "") != (c.DNS.KeyFile == "") {
		return errors.New("dns.endpoint and dns.key_file must be configured together")
	}
	if c.DNS.Endpoint != "" {
		if endpoint, err := url.ParseRequestURI(c.DNS.Endpoint); err != nil || endpoint.Scheme != "http" && endpoint.Scheme != "https" || endpoint.Host == "" {
			return errors.New("dns.endpoint must be an HTTP(S) URL")
		}
		if !filepath.IsAbs(c.DNS.KeyFile) {
			return errors.New("dns.key_file must be absolute")
		}
	}
	if !strings.Contains(c.Caddy.ActiveTemplate, "{hostnames}") {
		return errors.New("caddy.active_template must contain {hostnames}")
	}
	if c.Auth.BearerTokenFile == "" {
		return errors.New("auth.bearer_token_file is required")
	}
	return nil
}

func ReadSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(b))
	if value == "" {
		return "", errors.New("secret file is empty")
	}
	return value, nil
}
