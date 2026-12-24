package auth

import (
	"bytes"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

func newTLSRegistry(handler http.Handler) *httptest.Server {
	server := httptest.NewUnstartedServer(handler)
	var handshakeErrors bytes.Buffer
	server.Config.ErrorLog = log.New(&handshakeErrors, "", 0)
	server.StartTLS()
	ginkgo.DeferCleanup(func() {
		server.Close()
		// Plain HTTP never reaches a TLS server's handler.
		gomega.Expect(handshakeErrors.String()).To(gomega.BeEmpty())
	})
	return server
}

// Keep the registry on loopback without triggering Docker's implicit insecure policy.
func tunnelToRegistry(w http.ResponseWriter, port string) {
	upstream, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	go func() {
		io.Copy(upstream, client)
		upstream.Close()
	}()
	io.Copy(client, upstream)
}
