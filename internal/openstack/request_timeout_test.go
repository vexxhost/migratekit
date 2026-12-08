package openstack

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCloudRequestTimeout(t *testing.T) {
	for _, partialBody := range []bool{false, true} {
		name := "headers"
		if partialBody {
			name = "response-body"
		}
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if partialBody {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusMultipleChoices)
					_, _ = w.Write([]byte(`{"versions":`))
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			t.Setenv("OS_AUTH_URL", server.URL)
			t.Setenv("OS_USERNAME", "test-user")
			t.Setenv("OS_PASSWORD", "test-password")
			t.Setenv("OS_PROJECT_ID", "test-project")
			t.Setenv("OS_USER_DOMAIN_NAME", "Default")
			t.Setenv("OS_TOKEN", "")
			t.Setenv("MIGRATEKIT_OPENSTACK_REQUEST_TIMEOUT", "50ms")
			result := make(chan error, 1)
			go func() {
				_, err := NewClientSet(context.Background())
				result <- err
			}()
			select {
			case err := <-result:
				var timeout net.Error
				if !errors.As(err, &timeout) || !timeout.Timeout() {
					t.Fatalf("expected a request timeout, got %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cloud request did not return after its timeout")
			}
		})
	}
}

func TestInvalidCloudRequestTimeout(t *testing.T) {
	for _, value := range []string{"0", "-1s", "invalid"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("MIGRATEKIT_OPENSTACK_REQUEST_TIMEOUT", value)
			_, err := NewClientSet(context.Background())
			if err == nil || !strings.Contains(err.Error(), "MIGRATEKIT_OPENSTACK_REQUEST_TIMEOUT") {
				t.Fatalf("expected timeout validation before authentication, got %v", err)
			}
		})
	}
}

func TestClientSetPreservesDefaultTransportSettings(t *testing.T) {
	for _, key := range []string{"OS_AUTH_URL", "OS_USERNAME", "OS_USERID", "OS_PASSWORD", "OS_PASSCODE", "OS_PROJECT_ID", "OS_PROJECT_NAME", "OS_TENANT_ID", "OS_TENANT_NAME", "OS_DOMAIN_ID", "OS_DOMAIN_NAME", "OS_APPLICATION_CREDENTIAL_ID", "OS_APPLICATION_CREDENTIAL_NAME", "OS_APPLICATION_CREDENTIAL_SECRET", "OS_SYSTEM_SCOPE", "OS_REGION_NAME", "OS_INSECURE"} {
		t.Setenv(key, "")
	}
	t.Setenv("OS_REGION_NAME", "test-region")
	t.Setenv("OS_USERNAME", "test-user")
	t.Setenv("OS_PASSWORD", "test-password")
	t.Setenv("OS_DOMAIN_ID", "default")
	t.Setenv("OS_PROJECT_ID", "test-project")

	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Subject-Token", "token-1")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":{"expires_at":"2999-01-01T00:00:00Z","catalog":[` +
			`{"type":"volumev3","name":"cinder","endpoints":[{"interface":"public","region":"test-region","url":"` + api.URL + `/cinder/v3/test-project/"}]},` +
			`{"type":"compute","name":"nova","endpoints":[{"interface":"public","region":"test-region","url":"` + api.URL + `/nova/v2.1/"}]},` +
			`{"type":"network","name":"neutron","endpoints":[{"interface":"public","region":"test-region","url":"` + api.URL + `/neutron/v2.0/"}]}` +
			`]}}`))
	}))
	defer api.Close()
	t.Setenv("OS_AUTH_URL", api.URL+"/v3")

	clients, err := NewClientSet(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := clients.BlockStorage.HTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", clients.BlockStorage.HTTPClient.Transport)
	}
	if transport.Proxy == nil {
		t.Fatal("transport lost ProxyFromEnvironment")
	}
	if transport.TLSHandshakeTimeout == 0 || transport.IdleConnTimeout == 0 {
		t.Fatalf("transport lost default timeouts: tls=%v idle=%v", transport.TLSHandshakeTimeout, transport.IdleConnTimeout)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("transport lost ForceAttemptHTTP2")
	}
	if transport == http.DefaultTransport {
		t.Fatal("transport mutated http.DefaultTransport in place")
	}
}
