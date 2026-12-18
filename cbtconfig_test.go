/*
Copyright 2019 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestReadConfig(t *testing.T) {
	project := "test-project"
	instance := "test-instance"
	credentials := "test-credentials"
	adminEndpoint := "test-admin-endpoint"
	dataEndpoint := "test-data-endpoint"
	universeDomain := "test-universe-domain"
	certificateFile := "test-certificate-file"
	userAgent := "test-user-agent"
	authToken := "test-auth-token="
	timeout := time.Duration(42e9)
	// Read configuration from string containing spaces, tabs and empty lines.
	validConfig := fmt.Sprintf(`
        project=%s
        instance=%s
        creds=%s
        timeout=42s

        admin-endpoint =%s
        data-endpoint= %s
        universe-domain = %s
        cert-file=%s
        	user-agent   =  %s
           auth-token=%s  `,
		project, instance, credentials, adminEndpoint, dataEndpoint, universeDomain, certificateFile, userAgent, authToken)
	c, err := readConfig(bufio.NewScanner(strings.NewReader(validConfig)), "testfile")
	if err != nil {
		t.Fatalf("got unexpected error while reading config: %v", err)
	}
	if g, w := c.Project, project; g != w {
		t.Errorf("Project mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.Instance, instance; g != w {
		t.Errorf("Instance mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.Creds, credentials; g != w {
		t.Errorf("Credentials mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.AdminEndpoint, adminEndpoint; g != w {
		t.Errorf("AdminEndpoint mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.DataEndpoint, dataEndpoint; g != w {
		t.Errorf("DataEndpoint mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.UniverseDomain, universeDomain; g != w {
		t.Errorf("UniverseDomain mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.CertFile, certificateFile; g != w {
		t.Errorf("CertFile mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.UserAgent, userAgent; g != w {
		t.Errorf("UserAgent mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.AuthToken, authToken; g != w {
		t.Errorf("AuthToken mismatch\nGot: %s\nWant: %s", g, w)
	}
	if g, w := c.Timeout, timeout; g != w {
		t.Errorf("Timeout mismatch\nGot: %s\nWant: %s", g, w)
	}

	// Try to read an invalid config file and verify that it fails.
	unknownKey := fmt.Sprintf("%s\nunknown-key=some-value", validConfig)
	_, err = readConfig(bufio.NewScanner(strings.NewReader(unknownKey)), "unknown-key-testfile")
	if err == nil {
		t.Fatalf("missing expected error in unknown-key config file")
	}
	badLine := fmt.Sprintf("%s\nproject test-project", validConfig)
	_, err = readConfig(bufio.NewScanner(strings.NewReader(badLine)), "bad-line-testfile")
	if err == nil {
		t.Fatalf("missing expected error in bad-line config file")
	}
}

func makeGcloudConfig(project, universeDomain, accessToken string) *GcloudConfig {
	gc := &GcloudConfig{
		Credential: GcloudCredential{
			AccessToken: accessToken,
			Expiry:      time.Now().Add(time.Hour),
		},
	}
	gc.Configuration.Properties.Core.Project = project
	gc.Configuration.Properties.Core.UniverseDomain = universeDomain
	return gc
}

func TestApplyGcloudConfigUniverseDomain(t *testing.T) {
	tests := []struct {
		name               string
		initial            Config
		envUD              string
		gcloud             *GcloudConfig
		wantProject        string
		wantUniverseDomain string
		wantCredsUD        string
		wantTokenSourceSet bool
	}{
		{
			name:               "TPCFromGcloud",
			initial:            Config{},
			gcloud:             makeGcloudConfig("tpc-proj", "my-tpc.example", "tpc-tok"),
			wantProject:        "tpc-proj",
			wantUniverseDomain: "my-tpc.example",
			wantCredsUD:        "my-tpc.example",
			wantTokenSourceSet: true,
		},
		{
			name:               "DefaultGDUWhenGcloudEmpty",
			initial:            Config{},
			gcloud:             makeGcloudConfig("gdu-proj", "", "gdu-tok"),
			wantProject:        "gdu-proj",
			wantUniverseDomain: "",
			wantCredsUD:        "googleapis.com",
			wantTokenSourceSet: true,
		},
		{
			name:               "ExplicitFlagNotOverwrittenByGcloud",
			initial:            Config{UniverseDomain: "explicit.example"},
			gcloud:             makeGcloudConfig("tpc-proj", "my-tpc.example", "tpc-tok"),
			wantProject:        "tpc-proj",
			wantUniverseDomain: "explicit.example",
			wantCredsUD:        "my-tpc.example",
			wantTokenSourceSet: true,
		},
		{
			name:               "EnvVarNotOverwrittenByGcloud",
			initial:            Config{},
			envUD:              "env.example",
			gcloud:             makeGcloudConfig("tpc-proj", "my-tpc.example", "tpc-tok"),
			wantProject:        "tpc-proj",
			wantUniverseDomain: "",
			wantCredsUD:        "my-tpc.example",
			wantTokenSourceSet: true,
		},
		{
			name:               "ExplicitCredsSkipsGcloudTokenSource",
			initial:            Config{Creds: "/path/to/creds.json"},
			gcloud:             makeGcloudConfig("tpc-proj", "my-tpc.example", "tpc-tok"),
			wantProject:        "tpc-proj",
			wantUniverseDomain: "my-tpc.example",
			wantCredsUD:        "",
			wantTokenSourceSet: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(universeDomainEnvVar, tc.envUD)
			t.Setenv(emulatorHostEnvVar, "")
			c := tc.initial
			if err := c.applyGcloudConfig(tc.gcloud, "gcloud", nil); err != nil {
				t.Fatalf("applyGcloudConfig() unexpected error: %v", err)
			}
			if c.Project != tc.wantProject {
				t.Errorf("Project = %q, want %q", c.Project, tc.wantProject)
			}
			if c.UniverseDomain != tc.wantUniverseDomain {
				t.Errorf("UniverseDomain = %q, want %q", c.UniverseDomain, tc.wantUniverseDomain)
			}
			if c.CredsUniverseDomain != tc.wantCredsUD {
				t.Errorf("CredsUniverseDomain = %q, want %q", c.CredsUniverseDomain, tc.wantCredsUD)
			}
			if (c.TokenSource != nil) != tc.wantTokenSourceSet {
				t.Errorf("TokenSource != nil is %v, want %v", c.TokenSource != nil, tc.wantTokenSourceSet)
			}
		})
	}
}

func TestHelperGcloudConfigProcess(t *testing.T) {
	if os.Getenv("CBT_TEST_HELPER_GCLOUD") != "1" {
		return
	}
	fmt.Print(os.Getenv("CBT_TEST_HELPER_GCLOUD_JSON"))
	os.Exit(0)
}

func TestLoadGcloudConfigAndTokenSourceUniverseDomain(t *testing.T) {
	helperArgs := []string{"-test.run=TestHelperGcloudConfigProcess"}

	t.Run("ParsesUniverseDomainAndMatches", func(t *testing.T) {
		t.Setenv("CBT_TEST_HELPER_GCLOUD", "1")
		t.Setenv("CBT_TEST_HELPER_GCLOUD_JSON", `{
			"configuration": {
				"properties": {
					"core": {
						"project": "tpc-proj",
						"universe_domain": "my-tpc.example"
					}
				}
			},
			"credential": {
				"access_token": "tok-123",
				"token_expiry": "2099-01-01T00:00:00Z"
			}
		}`)

		gc, err := LoadGcloudConfig(os.Args[0], helperArgs)
		if err != nil {
			t.Fatalf("LoadGcloudConfig() error = %v", err)
		}
		if got, want := gc.Configuration.Properties.Core.Project, "tpc-proj"; got != want {
			t.Errorf("Project = %q, want %q", got, want)
		}
		if got, want := gc.Configuration.Properties.Core.UniverseDomain, "my-tpc.example"; got != want {
			t.Errorf("UniverseDomain = %q, want %q", got, want)
		}

		ts := &GcloudCmdTokenSource{
			Command:        os.Args[0],
			Args:           helperArgs,
			UniverseDomain: "my-tpc.example",
		}
		tok, err := ts.Token()
		if err != nil {
			t.Fatalf("Token() unexpected error: %v", err)
		}
		if tok.AccessToken != "tok-123" {
			t.Errorf("AccessToken = %q, want %q", tok.AccessToken, "tok-123")
		}
	})

	t.Run("RejectsUniverseDomainDriftOnRefresh", func(t *testing.T) {
		t.Setenv("CBT_TEST_HELPER_GCLOUD", "1")
		t.Setenv("CBT_TEST_HELPER_GCLOUD_JSON", `{
			"configuration": {
				"properties": {
					"core": {
						"project": "other-proj",
						"universe_domain": "other-tpc.example"
					}
				}
			},
			"credential": {
				"access_token": "tok-wrong",
				"token_expiry": "2099-01-01T00:00:00Z"
			}
		}`)

		ts := &GcloudCmdTokenSource{
			Command:        os.Args[0],
			Args:           helperArgs,
			UniverseDomain: "my-tpc.example",
		}
		if _, err := ts.Token(); err == nil {
			t.Fatal("Token() expected error on universe domain drift, got nil")
		}
	})

	t.Run("RejectsEmptyAccessTokenOnRefresh", func(t *testing.T) {
		t.Setenv("CBT_TEST_HELPER_GCLOUD", "1")
		t.Setenv("CBT_TEST_HELPER_GCLOUD_JSON", `{
			"configuration": {
				"properties": {
					"core": {
						"project": "tpc-proj",
						"universe_domain": "my-tpc.example"
					}
				}
			},
			"credential": {}
		}`)

		ts := &GcloudCmdTokenSource{
			Command:        os.Args[0],
			Args:           helperArgs,
			UniverseDomain: "my-tpc.example",
		}
		if _, err := ts.Token(); err == nil {
			t.Fatal("Token() expected error on empty access token, got nil")
		}
	})
}

func TestCheckFlagsSetFromGcloudFailure(t *testing.T) {
	t.Run("FailsWhenGcloudErrorsWithoutExplicitCreds", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "")
		t.Setenv(universeDomainEnvVar, "")

		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			return nil, errors.New("could not retrieve gcloud configuration: exit status 1")
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{
			Project:  "test-proj",
			Instance: "test-inst",
		}
		err := c.CheckFlags(ProjectAndInstanceRequired)
		if err == nil {
			t.Fatal("CheckFlags() = nil, want error when gcloud fails without explicit credentials")
		}
		if !strings.Contains(err.Error(), "gcloud credentials") {
			t.Errorf("CheckFlags() error = %v, want error mentioning gcloud credentials", err)
		}
		if c.TokenSource != nil {
			t.Errorf("TokenSource = %v, want nil", c.TokenSource)
		}
	})

	t.Run("FallsBackToADCWhenGcloudMissingInPATH", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "")
		t.Setenv(universeDomainEnvVar, "")
		t.Setenv("PATH", "")

		c := &Config{
			Project:  "test-proj",
			Instance: "test-inst",
		}
		if err := c.CheckFlags(ProjectAndInstanceRequired); err != nil {
			t.Fatalf("CheckFlags() unexpected error when gcloud is missing in PATH: %v", err)
		}
		if c.TokenSource != nil {
			t.Errorf("TokenSource = %v, want nil (ADC fallback)", c.TokenSource)
		}
		if c.CredsUniverseDomain != "" {
			t.Errorf("CredsUniverseDomain = %q, want empty", c.CredsUniverseDomain)
		}
	})

	t.Run("ReturnsMissingProjectWhenGcloudMissingInPATH", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "")
		t.Setenv(universeDomainEnvVar, "")
		t.Setenv("PATH", "")

		c := &Config{
			Instance: "test-inst",
		}
		err := c.CheckFlags(ProjectAndInstanceRequired)
		if err == nil || !strings.Contains(err.Error(), "missing -project") {
			t.Fatalf("CheckFlags() error = %v, want missing -project", err)
		}
	})

	t.Run("FailsWhenGcloudReturnsEmptyAccessToken", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "")
		t.Setenv(universeDomainEnvVar, "")

		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			return makeGcloudConfig("tpc-proj", "my-tpc.example", ""), nil
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{
			Project:  "tpc-proj",
			Instance: "test-inst",
		}
		err := c.CheckFlags(ProjectAndInstanceRequired)
		if err == nil {
			t.Fatal("CheckFlags() = nil, want error when gcloud returns empty access token")
		}
		if !strings.Contains(err.Error(), "access token") {
			t.Errorf("CheckFlags() error = %v, want error mentioning access token", err)
		}
	})

	t.Run("SucceedsWithEmulatorWhenGcloudUnavailable", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "localhost:8086")
		t.Setenv(universeDomainEnvVar, "")

		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			t.Fatal("loadGcloudConfig should not be called when BIGTABLE_EMULATOR_HOST and -project are set")
			return nil, nil
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{
			Project:  "test-proj",
			Instance: "test-inst",
		}
		if err := c.CheckFlags(ProjectAndInstanceRequired); err != nil {
			t.Fatalf("CheckFlags() unexpected error with emulator: %v", err)
		}
	})

	t.Run("SucceedsWithExplicitCredsWhenGcloudUnavailable", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "")

		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			t.Fatal("loadGcloudConfig should not be called when -creds and -project are set")
			return nil, nil
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{
			Project:  "test-proj",
			Instance: "test-inst",
			Creds:    "/path/to/creds.json",
		}
		if err := c.CheckFlags(ProjectAndInstanceRequired); err != nil {
			t.Fatalf("CheckFlags() unexpected error with -creds: %v", err)
		}
	})

	t.Run("SucceedsWithEnvCredsWhenGcloudUnavailable", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/path/to/creds.json")
		t.Setenv(emulatorHostEnvVar, "")

		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			t.Fatal("loadGcloudConfig should not be called when GOOGLE_APPLICATION_CREDENTIALS and -project are set")
			return nil, nil
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{
			Project:  "test-proj",
			Instance: "test-inst",
		}
		if err := c.CheckFlags(ProjectAndInstanceRequired); err != nil {
			t.Fatalf("CheckFlags() unexpected error with GOOGLE_APPLICATION_CREDENTIALS: %v", err)
		}
	})

	t.Run("ReturnsMissingProjectWithExplicitCredsWhenGcloudFails", func(t *testing.T) {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
		t.Setenv(emulatorHostEnvVar, "")

		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			return nil, errors.New("could not retrieve gcloud configuration")
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{
			Instance: "test-inst",
			Creds:    "/path/to/creds.json",
		}
		err := c.CheckFlags(ProjectAndInstanceRequired)
		if err == nil || !strings.Contains(err.Error(), "missing -project") {
			t.Fatalf("CheckFlags() error = %v, want missing -project", err)
		}
	})

	t.Run("SucceedsWithNoneRequiredWhenGcloudUnavailable", func(t *testing.T) {
		orig := loadGcloudConfig
		loadGcloudConfig = func(string, []string) (*GcloudConfig, error) {
			t.Fatal("loadGcloudConfig should not be called for NoneRequired")
			return nil, nil
		}
		t.Cleanup(func() { loadGcloudConfig = orig })

		c := &Config{}
		if err := c.CheckFlags(NoneRequired); err != nil {
			t.Fatalf("CheckFlags(NoneRequired) unexpected error: %v", err)
		}
	})
}

func TestCheckFlagsAccessTokenUniverseDomain(t *testing.T) {
	tests := []struct {
		name        string
		udFlag      string
		udEnv       string
		wantCredsUD string
	}{
		{
			name:        "FlagOverridesEnv",
			udFlag:      "flag.example",
			udEnv:       "env.example",
			wantCredsUD: "flag.example",
		},
		{
			name:        "EnvUsedWhenFlagUnset",
			udEnv:       "env.example",
			wantCredsUD: "env.example",
		},
		{
			name:        "DefaultsToGDU",
			wantCredsUD: "googleapis.com",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(universeDomainEnvVar, tc.udEnv)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
			// Ensure gcloud lookup cannot interfere with DefaultsToGDU.
			t.Setenv("PATH", "")

			c := &Config{
				Project:        "test-proj",
				Instance:       "test-inst",
				AccessToken:    "raw-access-token",
				UniverseDomain: tc.udFlag,
			}
			if err := c.CheckFlags(ProjectAndInstanceRequired); err != nil {
				t.Fatalf("CheckFlags() error = %v", err)
			}
			if c.TokenSource == nil {
				t.Fatal("TokenSource is nil, want static token source")
			}
			if c.CredsUniverseDomain != tc.wantCredsUD {
				t.Errorf("CredsUniverseDomain = %q, want %q", c.CredsUniverseDomain, tc.wantCredsUD)
			}
		})
	}
}

func startAuthCaptureServer(t *testing.T) (addr string, clientTLS *tls.Config, getAuth func(method string) string, callCount func() int) {
	t.Helper()

	ts := httptest.NewTLSServer(nil)
	cert := ts.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	ts.Close()

	var (
		mu         sync.Mutex
		authByMeth = make(map[string]string)
		totalCalls int
	)
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}})),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			method, _ := grpc.MethodFromServerStream(stream)
			mu.Lock()
			totalCalls++
			if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
				if vals := md.Get("authorization"); len(vals) > 0 && method != "" {
					authByMeth[method] = vals[0]
				}
			}
			mu.Unlock()
			if method == "/google.bigtable.v2.Bigtable/PingAndWarm" {
				_ = stream.RecvMsg(&emptypb.Empty{})
				return stream.SendMsg(&emptypb.Empty{})
			}
			return status.Error(codes.Unimplemented, "captured auth")
		}),
	)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	return lis.Addr().String(), &tls.Config{RootCAs: pool},
		func(method string) string {
			mu.Lock()
			defer mu.Unlock()
			return authByMeth[method]
		},
		func() int {
			mu.Lock()
			defer mu.Unlock()
			return totalCalls
		}
}

func TestClientsUniverseDomainValidation(t *testing.T) {
	t.Setenv("BIGTABLE_EMULATOR_HOST", "")

	origConfig := config
	t.Cleanup(func() {
		config = origConfig
	})

	tests := []struct {
		name           string
		configUD       string
		envUD          string
		credsUD        string
		wantRPCAllowed bool
	}{
		{
			name:           "MatchingTPCViaConfig",
			configUD:       "my-tpc.example",
			credsUD:        "my-tpc.example",
			wantRPCAllowed: true,
		},
		{
			name:           "MatchingTPCViaEnv",
			envUD:          "my-tpc.example",
			credsUD:        "my-tpc.example",
			wantRPCAllowed: true,
		},
		{
			name:           "MismatchEnvTPCWithGDUCredsBlocked",
			envUD:          "my-tpc.example",
			credsUD:        "googleapis.com",
			wantRPCAllowed: false,
		},
		{
			name:           "MismatchConfigGDUWithTPCCredsBlocked",
			configUD:       "googleapis.com",
			credsUD:        "my-tpc.example",
			wantRPCAllowed: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(universeDomainEnvVar, tc.envUD)
			addr, clientTLS, getAuth, callCount := startAuthCaptureServer(t)

			config = &Config{
				Project:             "test-project",
				Instance:            "test-instance",
				DataEndpoint:        addr,
				AdminEndpoint:       addr,
				UniverseDomain:      tc.configUD,
				CredsUniverseDomain: tc.credsUD,
				TokenSource:         oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}),
				TLSCreds:            credentials.NewTLS(clientTLS),
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			// Data client
			c, err := bigtable.NewClientWithConfig(ctx, config.Project, config.Instance, bigtable.ClientConfig{
				MetricsProvider:     bigtable.NoopMetricsProvider{},
				DisableDirectAccess: true,
				DisableSession:      true,
			}, getClientOpts(config.DataEndpoint)...)
			if err == nil {
				defer c.Close()
				_, err = c.Open("test-table").ReadRow(ctx, "k")
			}
			checkUniverseDomainResult(t, "data", "/google.bigtable.v2.Bigtable/ReadRows", err, tc.wantRPCAllowed, getAuth)

			// Table admin client
			ac, err := bigtable.NewAdminClient(ctx, config.Project, config.Instance, getClientOpts(config.AdminEndpoint)...)
			if err == nil {
				defer ac.Close()
				_, err = ac.Tables(ctx)
			}
			checkUniverseDomainResult(t, "admin", "/google.bigtable.admin.v2.BigtableTableAdmin/ListTables", err, tc.wantRPCAllowed, getAuth)

			// Instance admin client
			iac, err := bigtable.NewInstanceAdminClient(ctx, config.Project, getClientOpts(config.AdminEndpoint)...)
			if err == nil {
				defer iac.Close()
				_, err = iac.Instances(ctx)
			}
			checkUniverseDomainResult(t, "instance-admin", "/google.bigtable.admin.v2.BigtableInstanceAdmin/ListInstances", err, tc.wantRPCAllowed, getAuth)

			if !tc.wantRPCAllowed && callCount() != 0 {
				t.Errorf("server received %d RPCs on mismatched universe domain, want 0", callCount())
			}
		})
	}
}

func checkUniverseDomainResult(t *testing.T, clientName, method string, err error, wantRPCAllowed bool, getAuth func(string) string) {
	t.Helper()
	if wantRPCAllowed {
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("%s client error = %v, want gRPC Unimplemented from test server (meaning ValidateUniverseDomain succeeded)", clientName, err)
		}
		if got := getAuth(method); got != "Bearer test-token" {
			t.Errorf("%s (%s) authorization = %q, want %q", clientName, method, got, "Bearer test-token")
		}
		return
	}
	if err == nil {
		t.Errorf("%s client unexpectedly succeeded on universe domain mismatch", clientName)
		return
	}
	if !strings.Contains(err.Error(), "universe domain") {
		t.Errorf("%s client error = %v, want error mentioning universe domain", clientName, err)
	}
}

type recordingDNSResolver struct {
	serverAddr string
	mu         sync.Mutex
	targets    []string
}

func (r *recordingDNSResolver) Scheme() string { return "dns" }

func (r *recordingDNSResolver) Build(target resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) (resolver.Resolver, error) {
	r.mu.Lock()
	r.targets = append(r.targets, target.Endpoint())
	r.mu.Unlock()
	if err := cc.UpdateState(resolver.State{
		Addresses: []resolver.Address{{Addr: r.serverAddr}},
	}); err != nil {
		return nil, err
	}
	return nopResolver{}, nil
}

func (r *recordingDNSResolver) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.targets))
	copy(out, r.targets)
	return out
}

type nopResolver struct{}

func (nopResolver) ResolveNow(resolver.ResolveNowOptions) {}
func (nopResolver) Close()                                {}

func TestEnvUniverseDomainDefaultEndpoints(t *testing.T) {
	t.Setenv(emulatorHostEnvVar, "")
	t.Setenv(universeDomainEnvVar, "my-tpc.example")

	origConfig := config
	t.Cleanup(func() {
		config = origConfig
	})

	serverAddr, clientTLS, getAuth, _ := startAuthCaptureServer(t)
	clientTLS.ServerName = "127.0.0.1"

	config = &Config{
		Project:             "test-project",
		Instance:            "test-instance",
		CredsUniverseDomain: "my-tpc.example",
		TokenSource:         oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}),
		TLSCreds:            credentials.NewTLS(clientTLS),
	}

	makeCaptureOpts := func(endpoint string) ([]option.ClientOption, func() []string) {
		dnsRec := &recordingDNSResolver{serverAddr: serverAddr}
		var (
			mu         sync.Mutex
			dialTarget []string
		)
		dialer := func(ctx context.Context, addr string) (net.Conn, error) {
			if addr != serverAddr {
				mu.Lock()
				dialTarget = append(dialTarget, addr)
				mu.Unlock()
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", serverAddr)
		}
		opts := append(getClientOpts(endpoint),
			option.WithGRPCDialOption(grpc.WithResolvers(dnsRec)),
			option.WithGRPCDialOption(grpc.WithContextDialer(dialer)),
		)
		return opts, func() []string {
			targets := dnsRec.recorded()
			mu.Lock()
			targets = append(targets, dialTarget...)
			mu.Unlock()
			return targets
		}
	}

	assertTarget := func(t *testing.T, clientName string, targets []string, want string) {
		t.Helper()
		var found bool
		for _, target := range targets {
			if strings.Contains(target, "googleapis.com") {
				t.Errorf("%s dialed default universe endpoint %q when %s=my-tpc.example", clientName, target, universeDomainEnvVar)
			}
			if target == want {
				found = true
			}
		}
		if !found {
			t.Errorf("%s targets = %v, want %q", clientName, targets, want)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Data client with empty DataEndpoint and empty config.UniverseDomain.
	dataOpts, dataTargets := makeCaptureOpts(config.DataEndpoint)
	c, err := bigtable.NewClientWithConfig(ctx, config.Project, config.Instance, bigtable.ClientConfig{
		MetricsProvider:     bigtable.NoopMetricsProvider{},
		DisableDirectAccess: true,
		DisableSession:      true,
	}, dataOpts...)
	if err == nil {
		defer c.Close()
		_, err = c.Open("test-table").ReadRow(ctx, "k")
	}
	checkUniverseDomainResult(t, "data", "/google.bigtable.v2.Bigtable/ReadRows", err, true, getAuth)
	assertTarget(t, "data", dataTargets(), "bigtable.my-tpc.example:443")

	// Table admin client with empty AdminEndpoint and empty config.UniverseDomain.
	adminOpts, adminTargets := makeCaptureOpts(config.AdminEndpoint)
	ac, err := bigtable.NewAdminClient(ctx, config.Project, config.Instance, adminOpts...)
	if err == nil {
		defer ac.Close()
		_, err = ac.Tables(ctx)
	}
	checkUniverseDomainResult(t, "admin", "/google.bigtable.admin.v2.BigtableTableAdmin/ListTables", err, true, getAuth)
	assertTarget(t, "admin", adminTargets(), "bigtableadmin.my-tpc.example:443")

	// Instance admin client with empty AdminEndpoint and empty config.UniverseDomain.
	instOpts, instTargets := makeCaptureOpts(config.AdminEndpoint)
	iac, err := bigtable.NewInstanceAdminClient(ctx, config.Project, instOpts...)
	if err == nil {
		defer iac.Close()
		_, err = iac.Instances(ctx)
	}
	checkUniverseDomainResult(t, "instance-admin", "/google.bigtable.admin.v2.BigtableInstanceAdmin/ListInstances", err, true, getAuth)
	assertTarget(t, "instance-admin", instTargets(), "bigtableadmin.my-tpc.example:443")
}
