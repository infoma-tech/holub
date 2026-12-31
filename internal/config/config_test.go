package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoad(t *testing.T) {
	const good = "hostname: MX.example.org\npublicIPs: [192.0.2.1]\n"
	for name, tt := range map[string]struct {
		text string
		ok   bool
	}{
		"minimal":         {good, true},
		"misspelled key":  {good + "dataDirectory: /x\n", false},
		"no hostname":     {"publicIPs: [192.0.2.1]\n", false},
		"no address":      {"hostname: mx.example.org\n", false},
		"cert but no key": {good + "tls: {cert: a.pem}\n", false},
		"bad web name":    {good + "http: {hostname: \"a b\"}\n", false},
		"resolver":        {good + "monitor: {resolver: \"1.1.1.1:53\"}\n", true},
		"no port":         {good + "monitor: {resolver: 1.1.1.1}\n", false},
		"empty":           {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(file, []byte(tt.text), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(file)
			if (err == nil) != tt.ok {
				t.Fatalf("got %v", err)
			}
			if tt.ok && (c.Hostname != "mx.example.org" || c.DataDir != "/data" || c.SMTP.Listen != ":25" || c.HTTP.Hostname != c.Hostname) {
				t.Errorf("got %+v", c)
			}
		})
	}
}
