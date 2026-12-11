// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-substrate/substrate/pkg/proto/credproviderpb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// /healthz passes regardless of readiness; /readyz follows the ready flag.
func TestHealthHandler(t *testing.T) {
	var ready atomic.Bool
	h := healthHandler(&ready)

	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	if got := get("/healthz"); got != http.StatusOK {
		t.Errorf("/healthz before ready = %d, want 200", got)
	}
	if got := get("/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz before ready = %d, want 503", got)
	}

	ready.Store(true)
	if got := get("/readyz"); got != http.StatusOK {
		t.Errorf("/readyz when ready = %d, want 200", got)
	}

	ready.Store(false)
	if got := get("/readyz"); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz while draining = %d, want 503", got)
	}
	if got := get("/healthz"); got != http.StatusOK {
		t.Errorf("/healthz while draining = %d, want 200", got)
	}
}

// run rejects a missing flag, an unreadable file or a non-positive exchange
// timeout before it dials anything or binds a port.
func TestRunRequiresTLSFlags(t *testing.T) {
	const caller = "spiffe://cluster.local/ns/ate-system/sa/atenet-egress"
	policy := filepath.Join(t.TempDir(), "namespace-policy.yaml")
	if err := os.WriteFile(policy, []byte("policies: []\n"), 0o600); err != nil {
		t.Fatalf("writing the policy: %v", err)
	}
	absent := filepath.Join(t.TempDir(), "absent")
	tests := []struct {
		name             string
		serverBundle     string
		clientCAFile     string
		injectorIdentity string
		policyFile       string
		fetchTimeout     time.Duration
		wantErr          string
		// wantIs, if set, must be in the error chain; wantErr alone matches any
		// failure of the same step.
		wantIs error
	}{
		{name: "no server bundle", clientCAFile: "/ca.pem", injectorIdentity: caller, policyFile: policy, wantErr: "--server-cred-bundle"},
		{name: "no client CA", serverBundle: "/bundle.pem", injectorIdentity: caller, policyFile: policy, wantErr: "--client-ca-file"},
		{name: "no injector identity", serverBundle: "/bundle.pem", clientCAFile: "/ca.pem", policyFile: policy, wantErr: "--injector-identity"},
		{name: "no namespace policy", serverBundle: "/bundle.pem", clientCAFile: "/ca.pem", injectorIdentity: caller, wantErr: "--namespace-policy-file"},
		{name: "namespace policy unreadable", serverBundle: "/bundle.pem", clientCAFile: "/ca.pem", injectorIdentity: caller, policyFile: absent, wantErr: "namespace policy", wantIs: fs.ErrNotExist},
		{name: "exchange timeout not positive", serverBundle: "/bundle.pem", clientCAFile: "/ca.pem", injectorIdentity: caller, policyFile: policy, fetchTimeout: -time.Second, wantErr: "--exchange-timeout"},
		{name: "client CA unreadable", serverBundle: "/bundle.pem", clientCAFile: absent, injectorIdentity: caller, policyFile: policy, wantErr: "server credentials", wantIs: fs.ErrNotExist},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origBundle, origCA, origIdentity, origPolicy, origTimeout := *serverBundle, *clientCAFile, *injectorIdentity, *nsPolicyFile, *exchangeTimeout
			t.Cleanup(func() {
				*serverBundle, *clientCAFile, *injectorIdentity, *nsPolicyFile, *exchangeTimeout = origBundle, origCA, origIdentity, origPolicy, origTimeout
			})
			*serverBundle, *clientCAFile, *injectorIdentity, *nsPolicyFile = tc.serverBundle, tc.clientCAFile, tc.injectorIdentity, tc.policyFile
			if tc.fetchTimeout != 0 {
				*exchangeTimeout = tc.fetchTimeout
			}

			err := run(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("run() error = %v, want one mentioning %q", err, tc.wantErr)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("run() error = %v, want one wrapping %v", err, tc.wantIs)
			}
		})
	}
}

func TestBuildVersionPrefersExplicitVersion(t *testing.T) {
	orig := version
	t.Cleanup(func() { version = orig })

	version = "v9.9.9"
	if got := buildVersion(); !strings.HasPrefix(got, "v9.9.9") {
		t.Errorf("buildVersion() = %q, want it to start with v9.9.9", got)
	}
	version = ""
	if got := buildVersion(); got == "" {
		t.Error("buildVersion() is empty without an explicit version")
	}
}

func TestFormatVersion(t *testing.T) {
	rev := []debug.BuildSetting{{Key: "vcs.revision", Value: "4c269d0644769d5c0d9eb2df2089d9680df1dea0"}}
	for _, tc := range []struct {
		name, version string
		info          *debug.BuildInfo
		want          string
	}{
		{"no build info", "", nil, "dev"},
		{"explicit version wins", "v0.2.0", &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261019092712-4c269d064476"}, Settings: rev}, "v0.2.0 commit=4c269d0644769d5c0d9eb2df2089d9680df1dea0"},
		{"pseudo-version is not a release", "", &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261019092712-4c269d064476"}, Settings: rev}, "dev commit=4c269d0644769d5c0d9eb2df2089d9680df1dea0"},
		{"dirty pseudo-version is not a release", "", &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261019092712-4c269d064476+dirty"}}, "dev"},
		{"module release version", "", &debug.BuildInfo{Main: debug.Module{Version: "v0.2.0"}, Settings: rev}, "v0.2.0 commit=4c269d0644769d5c0d9eb2df2089d9680df1dea0"},
		{"devel", "", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, "dev"},
		{"modified tree", "", &debug.BuildInfo{Settings: append(rev, debug.BuildSetting{Key: "vcs.modified", Value: "true"})}, "dev commit=4c269d0644769d5c0d9eb2df2089d9680df1dea0-dirty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatVersion(tc.version, tc.info); got != tc.want {
				t.Errorf("formatVersion() = %q, want %q", got, tc.want)
			}
		})
	}
}

// blockingProvider blocks FetchSecret until release is closed or the call is
// canceled, closing entered once the call starts.
type blockingProvider struct {
	credproviderpb.UnimplementedCredentialProviderServer
	entered chan struct{}
	release chan struct{}
}

func (p *blockingProvider) FetchSecret(ctx context.Context, _ *credproviderpb.FetchSecretRequest) (*credproviderpb.FetchSecretResponse, error) {
	close(p.entered)
	select {
	case <-p.release:
		return &credproviderpb.FetchSecretResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func serveTestProvider(t *testing.T, provider credproviderpb.CredentialProviderServer, options ...grpc.ServerOption) (*grpc.Server, *grpc.ClientConn) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(options...)
	registerCredentialProvider(srv, provider)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return srv, conn
}

func startBlockingServer(t *testing.T, p *blockingProvider) (*grpc.Server, <-chan error) {
	t.Helper()
	srv, conn := serveTestProvider(t, p)
	result := make(chan error, 1)
	go func() {
		_, err := credproviderpb.NewCredentialProviderClient(conn).FetchSecret(t.Context(), &credproviderpb.FetchSecretRequest{})
		result <- err
	}()
	select {
	case <-p.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("FetchSecret never reached the server")
	}
	return srv, result
}

type testCredentialProvider struct {
	credproviderpb.UnimplementedCredentialProviderServer
}

func (testCredentialProvider) FetchSecret(_ context.Context, request *credproviderpb.FetchSecretRequest) (*credproviderpb.FetchSecretResponse, error) {
	if request.GetActorSpiffeId() != "spiffe://example.org/agent" {
		return nil, status.Error(codes.PermissionDenied, "actor denied")
	}
	return &credproviderpb.FetchSecretResponse{OpaqueBytes: []byte(request.GetUri())}, nil
}

func TestFetchSecretServiceNames(t *testing.T) {
	for _, method := range []string{
		credproviderpb.CredentialProvider_FetchSecret_FullMethodName,
		"/substrate.credprovider.v1.CredentialProvider/FetchSecret",
	} {
		t.Run(method, func(t *testing.T) {
			_, conn := serveTestProvider(t, testCredentialProvider{}, grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
				if info.FullMethod != method {
					return nil, status.Error(codes.Internal, "unexpected interceptor method: "+info.FullMethod)
				}
				return next(ctx, request)
			}))
			request := &credproviderpb.FetchSecretRequest{Uri: "ate-secret://example.org/test", ActorSpiffeId: "spiffe://example.org/agent"}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var response credproviderpb.FetchSecretResponse
			require.NoError(t, conn.Invoke(ctx, method, request, &response))
			require.Equal(t, []byte(request.GetUri()), response.GetOpaqueBytes())

			request.ActorSpiffeId = ""
			err := conn.Invoke(ctx, method, request, new(credproviderpb.FetchSecretResponse))
			require.Equal(t, codes.PermissionDenied, status.Code(err))
		})
	}
}

// gracefulStop returns once an in-flight call completes within the grace period.
func TestGracefulStopDrains(t *testing.T) {
	p := &blockingProvider{entered: make(chan struct{}), release: make(chan struct{})}
	srv, result := startBlockingServer(t, p)

	stopped := make(chan struct{})
	go func() {
		gracefulStop(srv, time.Minute)
		close(stopped)
	}()
	close(p.release)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("gracefulStop did not return after the in-flight call finished")
	}
	if err := <-result; err != nil {
		t.Errorf("in-flight FetchSecret = %v, want it to complete", err)
	}
}

// gracefulStop cuts off a call still running when the grace period ends.
func TestGracefulStopForcesAfterGrace(t *testing.T) {
	const grace = 100 * time.Millisecond
	p := &blockingProvider{entered: make(chan struct{}), release: make(chan struct{})}
	srv, result := startBlockingServer(t, p)

	start := time.Now()
	gracefulStop(srv, grace)
	if elapsed := time.Since(start); elapsed < grace || elapsed > 50*grace {
		t.Errorf("gracefulStop returned after %v, want about %v", elapsed, grace)
	}
	if err := <-result; err == nil {
		t.Error("in-flight FetchSecret succeeded, want it cut off")
	}
}
