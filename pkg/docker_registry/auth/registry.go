package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
)

var validHostPort = regexp.MustCompile("^" + reference.DomainRegexp.String() + "$")

func validateInsecureHost(address string) error {
	if strings.HasPrefix(address, "-") || strings.HasSuffix(address, "-") {
		return fmt.Errorf("invalid index name (%s). Cannot begin or end with a hyphen", address)
	}
	address = strings.TrimPrefix(strings.TrimPrefix(address, "https://"), "http://")
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if !validHostPort.MatchString(address) && net.ParseIP(host) == nil {
		return fmt.Errorf("insecure registry %s is not valid: invalid host %q", address, host)
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil {
			return fmt.Errorf("insecure registry %s is not valid: %w", address, err)
		}
		if n < 0 || n > 65535 {
			return fmt.Errorf("insecure registry %s is not valid: invalid port %q", address, port)
		}
	}
	return nil
}

func isLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ips, err := net.LookupIP(host)
	return err == nil && slices.ContainsFunc(ips, net.IP.IsLoopback)
}

func certsDir(host string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("ProgramData")+`\docker\certs.d`, strings.ReplaceAll(host, ":", ""))
	}
	if runtime.GOOS == "linux" && os.Getenv("ROOTLESSKIT_STATE_DIR") != "" {
		if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
			return filepath.Join(dir, "docker", "certs.d", host)
		}
		home := os.Getenv("HOME")
		if home == "" {
			if current, err := user.Current(); err == nil {
				home = current.HomeDir
			}
		}
		if home != "" {
			return filepath.Join(home, ".config", "docker", "certs.d", host)
		}
	}
	return filepath.Join("/etc/docker/certs.d", host)
}

func loadCertificates(ctx context.Context, cfg *tls.Config, dir string) error {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	has := func(name string) bool {
		return slices.ContainsFunc(files, func(f os.DirEntry) bool { return f.Name() == name })
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := file.Name()
		path := filepath.Join(dir, name)
		switch filepath.Ext(name) {
		case ".crt":
			if cfg.RootCAs == nil {
				cfg.RootCAs, err = x509.SystemCertPool()
				if err != nil {
					return fmt.Errorf("unable to get system cert pool: %w", err)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			cfg.RootCAs.AppendCertsFromPEM(data)
		case ".cert":
			key := strings.TrimSuffix(name, ".cert") + ".key"
			if !has(key) {
				return fmt.Errorf("missing key %s for client certificate %s. CA certificates must use the extension .crt", key, name)
			}
			pair, err := tls.LoadX509KeyPair(path, filepath.Join(dir, key))
			if err != nil {
				return err
			}
			cfg.Certificates = append(cfg.Certificates, pair)
		case ".key":
			cert := strings.TrimSuffix(name, ".key") + ".cert"
			if !has(cert) {
				return fmt.Errorf("missing client certificate %s for key %s", cert, name)
			}
		}
	}
	return nil
}
