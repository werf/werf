package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/containerd/log"
	"github.com/docker/distribution/registry/api/errcode"
	"github.com/docker/distribution/registry/client/auth"
	"github.com/docker/distribution/registry/client/auth/challenge"
	"github.com/docker/distribution/registry/client/transport"
	"github.com/docker/go-connections/tlsconfig"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.podman.io/image/v5/pkg/tlsclientconfig"
)

type Options struct {
	Hostname  string
	Username  string
	Password  string
	Insecure  bool
	UserAgent string
}

func Auth(ctx context.Context, options Options) (string, error) {
	if options.Hostname == "" || strings.ContainsAny(options.Hostname, "/\\?#@") {
		return "", errors.New("expected registry host[:port]")
	}
	if options.Insecure {
		if err := validateInsecureHost(options.Hostname); err != nil {
			return "", fmt.Errorf("unable to initiatiate registry service: %w", err)
		}
	}

	var httpsAnswered atomic.Bool
	return backoff.Retry(ctx, func() (string, error) {
		token, err := login(ctx, options, &httpsAnswered)
		if err != nil && !strings.Contains(err.Error(), "failed with status: 429") {
			return "", backoff.Permanent(err)
		}
		return token, err
	}, backoff.WithMaxElapsedTime(5*time.Minute))
}

func login(ctx context.Context, options Options, httpsAnswered *atomic.Bool) (string, error) {
	host := options.Hostname
	cfg := tlsconfig.ClientDefault()
	switch host {
	case "docker.io", "index.docker.io":
		// Login credentials belong to the Hub itself, never a pull mirror.
		host = "registry-1.docker.io"
	default:
		cfg.InsecureSkipVerify = options.Insecure || isLoopback(host)
		if !cfg.InsecureSkipVerify {
			if err := loadCertificates(ctx, cfg, certsDir(host)); err != nil {
				return "", err
			}
		}
	}

	schemes := []string{"https"}
	if cfg.InsecureSkipVerify {
		schemes = append(schemes, "http")
	}
	var lastErr error
	for _, scheme := range schemes {
		endpoint := &url.URL{Scheme: scheme, Host: host, Path: "/v2/"}
		token, err := loginV2(ctx, endpoint.String(), cfg, options, httpsAnswered)
		if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || unauthorized(err) {
			return token, err
		}
		log.G(ctx).WithError(err).WithField("endpoint", scheme+"://"+host).Info("Error logging in to endpoint, trying next endpoint")
		if httpsAnswered.Load() {
			return "", err
		}
		lastErr = err
	}
	return "", lastErr
}

// Docker stops endpoint selection only for a single unauthorized token error,
// not an error list or a status code returned by the registry itself.
func unauthorized(err error) bool {
	requestErr, ok := err.(*url.Error)
	if !ok {
		return false
	}
	registryErr, ok := requestErr.Err.(errcode.Error)
	return ok && registryErr.Code == errcode.ErrorCodeUnauthorized
}

// Observe the HTTPS probe at the transport boundary so a failed redirect
// cannot hide an earlier response. The flag survives rate-limit retries.
type challengeTransport struct {
	http.RoundTripper
	answered *atomic.Bool
}

var _ http.RoundTripper = (*challengeTransport)(nil)

func (t *challengeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if resp != nil {
		t.answered.Store(true)
	}
	return resp, err
}

func loginV2(ctx context.Context, endpoint string, cfg *tls.Config, options Options, httpsAnswered *atomic.Bool) (string, error) {
	base := tlsclientconfig.NewTransport()
	base.TLSClientConfig = cfg
	base.DisableKeepAlives = true
	var headers []transport.RequestModifier
	if options.UserAgent != "" {
		headers = append(headers, transport.NewHeaderRequestModifier(http.Header{"User-Agent": {options.UserAgent}}))
	}
	tr := transport.NewTransport(otelhttp.NewTransport(base), headers...)
	client := &http.Client{Transport: tr, Timeout: 15 * time.Second}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return "", err
	}
	if req.URL.Scheme == "https" {
		client.Transport = &challengeTransport{RoundTripper: tr, answered: httpsAnswered}
	}
	ping, err := client.Do(req)
	if err != nil {
		return "", err
	}
	ping.Body.Close()
	challenges := challenge.NewSimpleManager()
	if err := challenges.AddResponse(ping); err != nil {
		return "", err
	}

	creds := &credentials{username: options.Username, password: options.Password}
	if options.Username == "" {
		creds.token, creds.password = options.Password, ""
	}
	bearer := auth.NewTokenHandlerWithOptions(auth.TokenHandlerOptions{
		Transport: tr, Credentials: creds, OfflineAccess: true, ClientID: "docker",
	})
	client.Transport = transport.NewTransport(tr, auth.NewAuthorizer(challenges, bearer, auth.NewBasicHandler(creds)))
	resp, err := client.Do(req.Clone(ctx))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login attempt to %s failed with status: %d %s", endpoint, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return creds.token, nil
}

type credentials struct {
	username, password, token string
}

var _ auth.CredentialStore = (*credentials)(nil)

func (c *credentials) Basic(*url.URL) (string, string) {
	return c.username, c.password
}

func (c *credentials) RefreshToken(*url.URL, string) string {
	return c.token
}

func (c *credentials) SetRefreshToken(_ *url.URL, _, token string) {
	c.token = token
}
