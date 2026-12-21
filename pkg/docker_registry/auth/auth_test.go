package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/log"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"k8s.io/client-go/util/cert"
	"k8s.io/client-go/util/keyutil"
)

const registryIP = "192.0.2.3"

var proxyRequests atomic.Int32

func TestAuth(t *testing.T) {
	// Both ProxyFromEnvironment and Docker's certs.d lookup cache the environment.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyRequests.Add(1)
		if r.Method == http.MethodConnect {
			if host, port, err := net.SplitHostPort(r.Host); err == nil && host == registryIP {
				tunnelToRegistry(w, port)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	defer proxy.Close()

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "localhost,127.0.0.0/8,::1")
	t.Setenv("ROOTLESSKIT_STATE_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Registry login")
}

var _ = ginkgo.Describe("Auth", func() {
	ginkgo.DescribeTable("rejects invalid registry hosts before connecting", func(ctx ginkgo.SpecContext, host string, insecure bool) {
		before := proxyRequests.Load()
		_, err := Auth(ctx, Options{Hostname: host, Insecure: insecure})
		gomega.Expect(proxyRequests.Load()).To(gomega.Equal(before))
		gomega.Expect(err).To(gomega.MatchError("expected registry host[:port]"))
	},
		ginkgo.Entry("empty host", "", false),
		ginkgo.Entry("URL without a host", "https://", false),
		ginkgo.Entry("URL with a host", "https://docker.io", false),
		ginkgo.Entry("insecure URL", "http://192.0.2.1:5000", true),
	)

	ginkgo.DescribeTable("checks Basic credentials over the selected transport", func(ctx ginkgo.SpecContext, host string, tls bool, status int) {
		var attempts atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer ginkgo.GinkgoRecover()
			gomega.Expect(r.URL.Path).To(gomega.Equal("/v2/"))
			gomega.Expect(r.UserAgent()).To(gomega.Equal("test-agent"))
			user, password, ok := r.BasicAuth()
			if !ok {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			gomega.Expect(user).To(gomega.Equal("user"))
			gomega.Expect(password).To(gomega.Equal("password"))
			if attempts.Add(1) == 1 {
				w.WriteHeader(status)
			}
		})
		var server *httptest.Server
		if tls {
			server = newTLSRegistry(handler)
		} else {
			server = httptest.NewServer(handler)
			defer server.Close()
		}
		address := strings.Replace(server.Listener.Addr().String(), "127.0.0.1", host, 1)
		token, err := Auth(ctx, Options{Hostname: address, Username: "user", Password: "password", UserAgent: "test-agent"})
		gomega.Expect(token).To(gomega.BeEmpty())
		switch status {
		case 401:
			gomega.Expect(err).To(gomega.MatchError("login attempt to " + server.URL + "/v2/ failed with status: 401 Unauthorized"))
		case 429:
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(attempts.Load()).To(gomega.Equal(int32(2)))
			return
		default:
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}
		gomega.Expect(attempts.Load()).To(gomega.Equal(int32(1)))
	},
		ginkgo.Entry("prefers HTTPS with a self-signed certificate", "127.0.0.1", true, 200),
		ginkgo.Entry("allows localhost over HTTP", "localhost", false, 200),
		ginkgo.Entry("does not retry the last 401", "127.0.0.1", false, 401),
		ginkgo.Entry("retries the last 429", "127.0.0.1", false, 429),
		ginkgo.Entry("returns the HTTPS Basic refusal without trying HTTP", "127.0.0.1", true, 401),
		ginkgo.Entry("retries a 429 over HTTPS without trying HTTP", "127.0.0.1", true, 429),
	)

	ginkgo.It("does not try HTTP if the next HTTPS connection fails after a 429", func(ctx ginkgo.SpecContext) {
		var requests atomic.Int32
		server := httptest.NewUnstartedServer(nil)
		server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			defer ginkgo.GinkgoRecover()
			switch requests.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
				// Fail the retry before GotConn can mark TLS as established again.
				gomega.Expect(server.Listener.Close()).To(gomega.Succeed())
			}
		})
		server.StartTLS()
		defer server.Close()

		_, err := Auth(ctx, Options{Hostname: server.Listener.Addr().String(), Username: "user", Password: "password", Insecure: true})
		gomega.Expect(requests.Load()).To(gomega.Equal(int32(2)))
		var requestErr *url.Error
		gomega.Expect(errors.As(err, &requestErr)).To(gomega.BeTrue(), "expected a failed retry, got %v", err)
		gomega.Expect(requestErr.URL).To(gomega.Equal(server.URL + "/v2/"))
	})

	ginkgo.DescribeTable("requests an offline Bearer token", func(ctx ginkgo.SpecContext, response, wantError string) {
		var exchanges atomic.Int32
		server := newTLSRegistry(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer ginkgo.GinkgoRecover()
			gomega.Expect(r.UserAgent()).To(gomega.Equal("test-agent"))
			switch r.URL.Path {
			case "/v2/":
				if r.Header.Get("Authorization") == "Bearer access" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="https://%s/token",service="registry"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			case "/token":
				exchanges.Add(1)
				user, password, ok := r.BasicAuth()
				gomega.Expect(ok).To(gomega.BeTrue())
				gomega.Expect(user).To(gomega.Equal("user"))
				gomega.Expect(password).To(gomega.Equal("password"))
				gomega.Expect(r.URL.Query()).To(gomega.Equal(url.Values{
					"client_id": {"docker"}, "offline_token": {"true"}, "service": {"registry"}, "account": {"user"},
				}))
				if strings.HasPrefix(response, "{") {
					w.Header().Set("Content-Type", "application/json")
				}
				if wantError != "" {
					w.WriteHeader(http.StatusUnauthorized)
				}
				fmt.Fprint(w, response)
			default:
				http.NotFound(w, r)
			}
		}))
		address := server.Listener.Addr().String()
		token, err := Auth(ctx, Options{Hostname: address, Username: "user", Password: "password", UserAgent: "test-agent"})
		gomega.Expect(exchanges.Load()).To(gomega.Equal(int32(1)))
		if wantError != "" {
			gomega.Expect(err).To(gomega.MatchError(fmt.Sprintf(wantError, address)))
			gomega.Expect(token).To(gomega.BeEmpty())
			return
		}
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(token).To(gomega.Equal("identity"))
	},
		ginkgo.Entry("returns the refresh token", `{"token":"access","refresh_token":"identity"}`, ""),
		ginkgo.Entry("stops on a plain unauthorized token error", "bad login", `Get "https://%s/v2/": unauthorized: bad login`),
		ginkgo.Entry("returns the HTTPS token error list without trying HTTP", `{"errors":[{"code":"UNAUTHORIZED","message":"bad login"}]}`, `Get "https://%s/v2/": unauthorized: bad login`),
	)

	ginkgo.It("exchanges an identity token without a username and returns its replacement", func(ctx ginkgo.SpecContext) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer ginkgo.GinkgoRecover()
			if r.URL.Path == "/token" {
				gomega.Expect(r.Method).To(gomega.Equal(http.MethodPost))
				gomega.Expect(r.PostFormValue("grant_type")).To(gomega.Equal("refresh_token"))
				gomega.Expect(r.PostFormValue("refresh_token")).To(gomega.Equal("original"))
				gomega.Expect(r.PostFormValue("client_id")).To(gomega.Equal("docker"))
				fmt.Fprint(w, `{"access_token":"access","refresh_token":"rotated"}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer access" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="https://%s/token",service="registry"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		defer server.Close()
		token, err := Auth(ctx, Options{Hostname: server.Listener.Addr().String(), Password: "original"})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(token).To(gomega.Equal("rotated"))
	})

	ginkgo.It("cancels the initial challenge request while the registry is still waiting", func(ctx ginkgo.SpecContext) {
		loginCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		release := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer server.Close()
		defer close(release)

		result := make(chan error, 1)
		go func() {
			_, err := Auth(loginCtx, Options{Hostname: server.Listener.Addr().String()})
			result <- err
		}()
		gomega.Eventually(result).WithTimeout(3 * time.Second).Should(gomega.Receive(gomega.MatchError(context.Canceled)))
	})

	ginkgo.DescribeTable("reports a forbidden login", func(ctx ginkgo.SpecContext, tokenChallenge bool, message string) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tokenChallenge && r.URL.Path == "/v2/" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/token"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"errors":[{"code":"DENIED","message":"access forbidden"}]}`)
		}))
		defer server.Close()
		var output strings.Builder
		logger := logrus.New()
		logger.SetOutput(&output)
		host := server.Listener.Addr().String()
		_, err := Auth(log.WithLogger(ctx, logrus.NewEntry(logger)), Options{Hostname: host, Username: "user", Password: "password"})
		gomega.Expect(err).To(gomega.MatchError(fmt.Sprintf(message, host)))
		gomega.Expect(output.String()).To(gomega.MatchRegexp("trying next endpoint.*(403 Forbidden|denied: access forbidden)"))
	},
		ginkgo.Entry("from the registry", false, "login attempt to http://%s/v2/ failed with status: 403 Forbidden"),
		ginkgo.Entry("from the token service", true, `Get "http://%s/v2/": denied: access forbidden`),
	)

	ginkgo.DescribeTable("does not try HTTP after the registry completes TLS", func(ctx ginkgo.SpecContext, earlyHints bool) {
		var requests atomic.Int32
		server := newTLSRegistry(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if earlyHints {
				w.WriteHeader(http.StatusEarlyHints)
			}
			panic(http.ErrAbortHandler)
		}))
		_, err := Auth(ctx, Options{Hostname: server.Listener.Addr().String(), Insecure: true})
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(server.URL + "/v2/")))
		gomega.Expect(requests.Load()).To(gomega.Equal(int32(1)))
	},
		ginkgo.Entry("connection dropped after 103 Early Hints", true),
		ginkgo.Entry("connection dropped before any response headers", false),
	)

	ginkgo.It("still retries an HTTP registry when only its token service uses HTTPS", func(ctx ginkgo.SpecContext) {
		issuer := newTLSRegistry(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"token":"access"}`)
		}))
		realm := strings.Replace(issuer.URL, "127.0.0.1", "localhost", 1)
		var attempts atomic.Int32
		registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer access" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, realm))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
			}
		}))
		defer registry.Close()
		_, err := Auth(ctx, Options{Hostname: registry.Listener.Addr().String(), Username: "user", Password: "password", Insecure: true})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(attempts.Load()).To(gomega.Equal(int32(2)))
	})

	ginkgo.It("keeps the HTTPS error when a redirect target closes the connection", func(ctx ginkgo.SpecContext) {
		server := newTLSRegistry(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				http.Redirect(w, r, "/unavailable", http.StatusFound)
				return
			}
			panic(http.ErrAbortHandler)
		}))
		_, err := Auth(ctx, Options{Hostname: server.Listener.Addr().String(), Insecure: true})
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(server.URL + "/unavailable")))
	})

	ginkgo.It("follows redirects on both requests", func(ctx ginkgo.SpecContext) {
		var visits atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				http.Redirect(w, r, "/landing", http.StatusFound)
				return
			}
			visits.Add(1)
		}))
		defer server.Close()
		_, err := Auth(ctx, Options{Hostname: server.Listener.Addr().String()})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(visits.Load()).To(gomega.Equal(int32(2)))
	})

	ginkgo.DescribeTable("uses the environment proxy and contacts only the login endpoint", func(ctx ginkgo.SpecContext, host string, insecure bool, want string) {
		proxy, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: host}})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(proxy).NotTo(gomega.BeNil())
		gomega.Expect(proxy.String()).To(gomega.Equal(os.Getenv("HTTPS_PROXY")))
		_, err = Auth(ctx, Options{Hostname: host, Insecure: insecure})
		gomega.Expect(err).To(gomega.MatchError(want))
	},
		ginkgo.Entry("Docker Hub never uses an insecure mirror", "docker.io", true, `Get "https://registry-1.docker.io/v2/": Forbidden`),
		ginkgo.Entry("Docker Hub index", "index.docker.io", false, `Get "https://registry-1.docker.io/v2/": Forbidden`),
		ginkgo.Entry("explicit registry host honors insecure", "registry-1.docker.io", true, "login attempt to http://registry-1.docker.io/v2/ failed with status: 418 I'm a teapot"),
		ginkgo.Entry("secure registry", "192.0.2.1:5000", false, `Get "https://192.0.2.1:5000/v2/": Forbidden`),
	)

	ginkgo.It("rejects an invalid insecure registry before connecting", func(ctx ginkgo.SpecContext) {
		_, err := Auth(ctx, Options{Hostname: "registry.test:65536", Insecure: true})
		gomega.Expect(err).To(gomega.MatchError(`unable to initiatiate registry service: insecure registry registry.test:65536 is not valid: invalid port "65536"`))
	})

	ginkgo.DescribeTable("loads certificates from rootless Docker certs.d", func(ctx ginkgo.SpecContext, mutualTLS bool) {
		if runtime.GOOS != "linux" {
			ginkgo.Skip("RootlessKit certs.d is Linux-only")
		}
		chain, key, err := cert.GenerateSelfSignedCertKey(registryIP, nil, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		pair, err := tls.X509KeyPair(chain, key)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user, password, ok := r.BasicAuth(); !ok || user != "user" || password != "password" {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
		var clientCert, clientKey []byte
		if mutualTLS {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			client, err := cert.NewSelfSignedCACert(cert.Config{CommonName: "test-client"}, key)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			server.TLS.ClientAuth = tls.RequireAndVerifyClientCert
			server.TLS.ClientCAs = x509.NewCertPool()
			server.TLS.ClientCAs.AddCert(client)
			clientCert, err = cert.EncodeCertificates(client)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			clientKey, err = keyutil.MarshalPrivateKeyToPEM(key)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}
		server.StartTLS()
		defer server.Close()

		_, port, err := net.SplitHostPort(server.Listener.Addr().String())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		opts := Options{Hostname: net.JoinHostPort(registryIP, port), Username: "user", Password: "password"}
		_, err = Auth(ctx, opts)
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("certificate signed by unknown authority")))

		dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "docker", "certs.d", opts.Hostname)
		gomega.Expect(os.MkdirAll(dir, 0o700)).To(gomega.Succeed())
		ginkgo.DeferCleanup(os.RemoveAll, dir)
		_, ca := pem.Decode(chain)
		gomega.Expect(os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600)).To(gomega.Succeed())
		if mutualTLS {
			_, err = Auth(ctx, opts)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("certificate required")))
			gomega.Expect(os.WriteFile(filepath.Join(dir, "client.cert"), clientCert, 0o600)).To(gomega.Succeed())
			gomega.Expect(os.WriteFile(filepath.Join(dir, "client.key"), clientKey, 0o600)).To(gomega.Succeed())
		}
		_, err = Auth(ctx, opts)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	},
		ginkgo.Entry("trusts a registry only after its CA is installed", false),
		ginkgo.Entry("presents the client certificate and key for mutual TLS", true),
	)

	ginkgo.It("reports an incomplete client key pair in rootless Docker certs.d", func(ctx ginkgo.SpecContext) {
		if runtime.GOOS != "linux" {
			ginkgo.Skip("RootlessKit certs.d is Linux-only")
		}
		const host = "192.0.2.2:5000"
		dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "docker", "certs.d", host)
		gomega.Expect(os.MkdirAll(dir, 0o700)).To(gomega.Succeed())
		gomega.Expect(os.WriteFile(filepath.Join(dir, "client.cert"), nil, 0o600)).To(gomega.Succeed())
		_, err := Auth(ctx, Options{Hostname: host})
		gomega.Expect(err).To(gomega.MatchError("missing key client.key for client certificate client.cert. CA certificates must use the extension .crt"))
	})
})
