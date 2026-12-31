// Package config reads holub.yaml.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"

	"go.yaml.in/yaml/v3"

	"github.com/infoma-tech/holub/internal/address"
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
	// The rest is for the users' programs, and needs a TLS certificate.
	Submission Submission `yaml:"submission"`
	IMAP       IMAP       `yaml:"imap"`
	// HTTP serves the settings that mail programs and other servers look up. An
	// ingress in front of it provides TLS.
	HTTP HTTP `yaml:"http"`
	// Metrics is for Prometheus. It has no login, so keep it inside the cluster.
	Metrics Metrics `yaml:"metrics"`
	Monitor Monitor `yaml:"monitor"`
}

// TLS names PEM files. Without them the server receives mail unencrypted, and
// users cannot log in.
type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type SMTP struct {
	Listen string `yaml:"listen"`
}

type Submission struct {
	Listen   string `yaml:"listen"`   // TLS from the start
	StartTLS string `yaml:"startTLS"` // for programs that cannot do that
}

type IMAP struct {
	Listen string `yaml:"listen"` // TLS from the start
}

type Metrics struct {
	Listen string `yaml:"listen"` // empty: off
}

type Monitor struct {
	// Resolver is the DNS server that the checks ask, such as 1.1.1.1:53. Set it
	// when the server's own DNS answers differently from the public one.
	Resolver netip.AddrPort `yaml:"resolver"`
}

type HTTP struct {
	Listen string `yaml:"listen"`
	// Hostname is the name of the web interface. The server's name is the default;
	// an ingress with an address of its own needs another one.
	Hostname string `yaml:"hostname"`
}

func Load(file string) (Config, error) {
	c := Config{
		DataDir:    "/data",
		SMTP:       SMTP{Listen: ":25"},
		Submission: Submission{Listen: ":465", StartTLS: ":587"},
		IMAP:       IMAP{Listen: ":993"},
		HTTP:       HTTP{Listen: ":8080"},
	}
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
	if c.HTTP.Hostname == "" {
		c.HTTP.Hostname = host
	} else if c.HTTP.Hostname, err = address.ParseDomain(c.HTTP.Hostname); err != nil {
		return fmt.Errorf("http.hostname: %w", err)
	}
	if len(c.PublicIPs) == 0 {
		return errors.New("publicIPs: at least one address is required")
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return errors.New("tls: set both cert and key, or neither")
	}
	return nil
}
