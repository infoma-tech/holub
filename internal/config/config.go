// Package config reads interceptor.yaml.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"

	"go.yaml.in/yaml/v3"

	"github.com/infoma-tech/interceptor/internal/address"
)

type Config struct {
	// Hostname is the server's public name: the MX host, and the name in its
	// greeting and in the headers it adds.
	Hostname string `yaml:"hostname"`
	// PublicIPs are the addresses the world sees. A pod behind NAT cannot find
	// them out by itself.
	PublicIPs []netip.Addr `yaml:"publicIPs"`
	DataDir   string       `yaml:"dataDir"`
	TLS       TLS          `yaml:"tls"`
	SMTP      SMTP         `yaml:"smtp"`
}

// TLS names PEM files. Without them the server does not offer STARTTLS.
type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type SMTP struct {
	Listen string `yaml:"listen"`
}

func Load(file string) (Config, error) {
	c := Config{DataDir: "/data", SMTP: SMTP{Listen: ":25"}}
	f, err := os.Open(file)
	if err != nil {
		return Config{}, err
	}
	defer func() { _ = f.Close() }()
	d := yaml.NewDecoder(f)
	d.KnownFields(true) // a misspelled key is an error, not a silent default
	if err := d.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", file, err)
	}
	if err := c.check(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

func (c *Config) check() error {
	host, err := address.ParseDomain(c.Hostname)
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	c.Hostname = host
	if len(c.PublicIPs) == 0 {
		return errors.New("publicIPs: at least one address is required")
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return errors.New("tls: set both cert and key, or neither")
	}
	return nil
}
