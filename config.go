package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
)

// Config is config.json in the data folder. It is written with these defaults on first start.
type Config struct {
	Name          string  `json:"name"`           // Shown in the app and on the control page.
	Listen        string  `json:"listen"`         // Where the app connects.
	AdminListen   string  `json:"admin_listen"`   // Where the control page is.
	PublicAddress string  `json:"public_address"` // The address students type in. Shown next to their codes.
	DefaultLimit  float64 `json:"default_limit_gb"`
	TLSCert       string  `json:"tls_cert"`
	TLSKey        string  `json:"tls_key"`
	// BehindProxy is for a program on this machine that adds HTTPS, such as Caddy or a Cloudflare Tunnel.
	BehindProxy bool `json:"behind_proxy"`
	// NetBird allows plain HTTP on 100.64.x.x to 100.127.x.x. Only for the demo: other networks use this range too.
	NetBird bool `json:"netbird"`
	// FilesFolder is where note files go, such as a folder on a NAS. Empty means "files" in the data folder.
	FilesFolder string `json:"files_folder"`
}

func defaultConfig() Config {
	return Config{Name: "NoteTake", Listen: "127.0.0.1:8480", AdminListen: "127.0.0.1:8481", DefaultLimit: 1}
}

func (c Config) defaultLimitBytes() int64 { return int64(c.DefaultLimit * (1 << 30)) }
func (c Config) hasTLS() bool             { return c.TLSCert != "" }

func loadConfig(folder string) (Config, error) {
	c := defaultConfig()
	path := filepath.Join(folder, "config.json")
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return c, err
		}
		content, _ = json.MarshalIndent(c, "", "  ")
		return c, os.WriteFile(path, append(content, '\n'), 0o600)
	}
	if err != nil {
		return c, err
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields() // A typo in a setting should not go unnoticed.
	if err := decoder.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// NetBird gives devices addresses from this range. Traffic between them is already encrypted.
var netbird = netip.MustParsePrefix("100.64.0.0/10")

func (c Config) check() error {
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return errors.New("tls_cert and tls_key must be set together")
	}
	if c.DefaultLimit <= 0 {
		return errors.New("default_limit_gb must be more than 0")
	}
	for _, setting := range []struct{ name, address string }{{"listen", c.Listen}, {"admin_listen", c.AdminListen}} {
		at, err := netip.ParseAddrPort(setting.address)
		if err != nil {
			return fmt.Errorf(`%s must be an IP address and a port, such as "127.0.0.1:8480"`, setting.name)
		}
		ip := at.Addr().Unmap()
		if c.BehindProxy && !ip.IsLoopback() {
			return fmt.Errorf("with behind_proxy, %s must start with 127.0.0.1, so nobody can go around the proxy", setting.name)
		}
		if !c.hasTLS() && !ip.IsLoopback() && !(c.NetBird && netbird.Contains(ip)) {
			return fmt.Errorf("%s: passwords would travel unencrypted. Set tls_cert and tls_key, use 127.0.0.1, or use a NetBird address with netbird set to true", setting.name)
		}
	}
	return nil
}
