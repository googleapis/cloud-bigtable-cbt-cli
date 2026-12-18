/*
Copyright 2015 Google LLC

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
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/ioutil"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sys/execabs"
	"google.golang.org/grpc/credentials"
)

const (
	defaultUniverseDomain = "googleapis.com"
	universeDomainEnvVar  = "GOOGLE_CLOUD_UNIVERSE_DOMAIN"
	emulatorHostEnvVar    = "BIGTABLE_EMULATOR_HOST"
)

var loadGcloudConfig = LoadGcloudConfig

// Config represents a configuration.
type Config struct {
	Project, Instance   string                           // required
	Creds               string                           // optional
	AdminEndpoint       string                           // optional
	DataEndpoint        string                           // optional
	UniverseDomain      string                           // optional
	CertFile            string                           // optional
	UserAgent           string                           // optional
	AccessToken         string                           // optional
	AuthToken           string                           // optional
	Timeout             time.Duration                    // optional
	TokenSource         oauth2.TokenSource               // derived
	CredsUniverseDomain string                           // derived
	TLSCreds            credentials.TransportCredentials // derived
}

// RequiredFlags describes the flag requirements for a cbt command.
type RequiredFlags uint

const (
	// NoneRequired specifies that not flags are required.
	NoneRequired RequiredFlags = 0
	// ProjectRequired specifies that the -project flag is required.
	ProjectRequired RequiredFlags = 1 << iota
	// InstanceRequired specifies that the -instance flag is required.
	InstanceRequired
	// ProjectAndInstanceRequired specifies that both -project and -instance is required.
	ProjectAndInstanceRequired = ProjectRequired | InstanceRequired
)

// RegisterFlags registers a set of standard flags for this config.
// It should be called before flag.Parse.
func (c *Config) RegisterFlags() {
	flag.StringVar(&c.Project, "project", c.Project, "project ID. If unset uses gcloud configured project")
	flag.StringVar(&c.Instance, "instance", c.Instance, "Cloud Bigtable instance")
	flag.StringVar(&c.Creds, "creds", c.Creds, "Path to the credentials file. If set, uses the application credentials in this file")
	flag.StringVar(&c.AdminEndpoint, "admin-endpoint", c.AdminEndpoint, "Override the admin api endpoint")
	flag.StringVar(&c.DataEndpoint, "data-endpoint", c.DataEndpoint, "Override the data api endpoint")
	flag.StringVar(&c.UniverseDomain, "universe-domain", c.UniverseDomain, "Override the universe domain")
	flag.StringVar(&c.CertFile, "cert-file", c.CertFile, "Override the TLS certificates file")
	flag.StringVar(&c.UserAgent, "user-agent", c.UserAgent, "Override the user agent string")
	flag.StringVar(&c.AccessToken, "access-token", c.AccessToken, "if set, use access token for requests")
	flag.StringVar(&c.AuthToken, "auth-token", c.AuthToken, "if set, use IAM Auth Token for requests")
	flag.DurationVar(&c.Timeout, "timeout", c.Timeout,
		"Timeout (e.g. 10s, 100ms, 5m )")
}

// CheckFlags checks that the required config values are set.
func (c *Config) CheckFlags(required RequiredFlags) error {
	var missing []string
	if c.CertFile != "" {
		b, err := ioutil.ReadFile(c.CertFile)
		if err != nil {
			return fmt.Errorf("failed to load certificates from %s: %v", c.CertFile, err)
		}

		cp := x509.NewCertPool()
		if !cp.AppendCertsFromPEM(b) {
			return fmt.Errorf("failed to append certificates from %s", c.CertFile)
		}

		c.TLSCreds = credentials.NewTLS(&tls.Config{RootCAs: cp})
	}
	if required != NoneRequired {
		if c.Creds != "" && c.AccessToken != "" {
			return fmt.Errorf("-creds and -access-token should not both be specified")
		}
		err := c.SetFromGcloud()
		if c.AccessToken != "" {
			c.TokenSource = oauth2.StaticTokenSource(&oauth2.Token{AccessToken: c.AccessToken})
			c.CredsUniverseDomain = c.effectiveUniverseDomain()
		} else if err != nil && c.Creds == "" && os.Getenv(emulatorHostEnvVar) == "" {
			if errors.Is(err, execabs.ErrNotFound) {
				log.Printf("gcloud not found in PATH, falling back to Application Default Credentials")
			} else {
				return fmt.Errorf("failed to load gcloud credentials: %w (specify -creds, GOOGLE_APPLICATION_CREDENTIALS, or -access-token to override)", err)
			}
		}
	}
	if required&ProjectRequired != 0 && c.Project == "" {
		missing = append(missing, "-project")
	}
	if required&InstanceRequired != 0 && c.Instance == "" {
		missing = append(missing, "-instance")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, " and "))
	}
	return nil
}

// Filename returns the filename consulted for standard configuration.
func Filename() string {
	// TODO(dsymonds): Might need tweaking for Windows.
	return filepath.Join(os.Getenv("HOME"), ".cbtrc")
}

// Load loads a .cbtrc file.
// If the file is not present, an empty config is returned.
func Load() (*Config, error) {
	filename := Filename()
	data, err := ioutil.ReadFile(filename)
	if err != nil {
		// silent fail if the file isn't there
		if os.IsNotExist(err) {
			return &Config{}, nil
		}
		return nil, fmt.Errorf("reading %s: %v", filename, err)
	}
	s := bufio.NewScanner(bytes.NewReader(data))
	return readConfig(s, filename)
}

func readConfig(s *bufio.Scanner, filename string) (*Config, error) {
	c := new(Config)
	for s.Scan() {
		line := s.Text()
		// Ignore empty lines.
		if strings.TrimSpace(line) == "" {
			continue
		}
		i := strings.Index(line, "=")
		if i < 0 {
			return nil, fmt.Errorf("bad line in %s: %q", filename, line)
		}
		key, val := strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:])
		switch key {
		default:
			return nil, fmt.Errorf("unknown key in %s: %q", filename, key)
		case "project":
			c.Project = val
		case "instance":
			c.Instance = val
		case "creds":
			c.Creds = val
		case "admin-endpoint":
			c.AdminEndpoint = val
		case "data-endpoint":
			c.DataEndpoint = val
		case "universe-domain":
			c.UniverseDomain = val
		case "cert-file":
			c.CertFile = val
		case "user-agent":
			c.UserAgent = val
		case "auth-token":
			c.AuthToken = val
		case "timeout":
			timeout, err := time.ParseDuration(val)
			if err != nil {
				return nil, err
			}
			c.Timeout = timeout
		}

	}
	return c, s.Err()
}

// GcloudCredential holds gcloud credential information.
type GcloudCredential struct {
	AccessToken string    `json:"access_token"`
	Expiry      time.Time `json:"token_expiry"`
}

// Token creates an oauth2 token using gcloud credentials.
func (cred *GcloudCredential) Token() *oauth2.Token {
	return &oauth2.Token{AccessToken: cred.AccessToken, TokenType: "Bearer", Expiry: cred.Expiry}
}

// GcloudConfig holds gcloud configuration values.
type GcloudConfig struct {
	Configuration struct {
		Properties struct {
			Core struct {
				Project        string `json:"project"`
				UniverseDomain string `json:"universe_domain"`
			} `json:"core"`
		} `json:"properties"`
	} `json:"configuration"`
	Credential GcloudCredential `json:"credential"`
}

func normalizeUniverseDomain(ud string) string {
	ud = strings.TrimSpace(ud)
	if ud == "" {
		return defaultUniverseDomain
	}
	return ud
}

func (c *Config) effectiveUniverseDomain() string {
	if ud := strings.TrimSpace(c.UniverseDomain); ud != "" {
		return ud
	}
	if ud := strings.TrimSpace(os.Getenv(universeDomainEnvVar)); ud != "" {
		return ud
	}
	return defaultUniverseDomain
}

// GcloudCmdTokenSource holds the command arguments. It is only intended to be set by the program.
// TODO(deklerk): Can this be unexported?
type GcloudCmdTokenSource struct {
	Command        string
	Args           []string
	UniverseDomain string
}

// Token implements the oauth2.TokenSource interface
func (g *GcloudCmdTokenSource) Token() (*oauth2.Token, error) {
	gcloudConfig, err := LoadGcloudConfig(g.Command, g.Args)
	if err != nil {
		return nil, err
	}
	if g.UniverseDomain != "" {
		gotUD := normalizeUniverseDomain(gcloudConfig.Configuration.Properties.Core.UniverseDomain)
		wantUD := normalizeUniverseDomain(g.UniverseDomain)
		if gotUD != wantUD {
			return nil, fmt.Errorf("gcloud universe domain %q does not match expected universe domain %q", gotUD, wantUD)
		}
	}
	if strings.TrimSpace(gcloudConfig.Credential.AccessToken) == "" {
		return nil, fmt.Errorf("gcloud configuration did not return an access token")
	}
	return gcloudConfig.Credential.Token(), nil
}

// LoadGcloudConfig retrieves the gcloud configuration values we need use via the
// 'config-helper' command
func LoadGcloudConfig(gcloudCmd string, gcloudCmdArgs []string) (*GcloudConfig, error) {
	out, err := execabs.Command(gcloudCmd, gcloudCmdArgs...).Output()
	if err != nil {
		return nil, fmt.Errorf("could not retrieve gcloud configuration: %w", err)
	}

	var gcloudConfig GcloudConfig
	if err := json.Unmarshal(out, &gcloudConfig); err != nil {
		return nil, fmt.Errorf("could not parse gcloud configuration: %w", err)
	}

	return &gcloudConfig, nil
}

// SetFromGcloud retrieves and sets any missing config values from the gcloud
// configuration if possible.
func (c *Config) SetFromGcloud() error {
	useEmulator := os.Getenv(emulatorHostEnvVar) != ""

	if c.AccessToken == "" && !useEmulator {
		if c.Creds == "" {
			c.Creds = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
			if c.Creds == "" {
				log.Printf("-creds flag unset, will use gcloud credential")
			}
		} else {
			os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", c.Creds)
		}
	}

	if c.Project == "" {
		log.Printf("-project flag unset, will use gcloud active project")
	}

	if c.Project != "" && (useEmulator || c.Creds != "" || (c.AccessToken != "" && (strings.TrimSpace(c.UniverseDomain) != "" || strings.TrimSpace(os.Getenv(universeDomainEnvVar)) != ""))) {
		return nil
	}

	gcloudCmd := "gcloud"
	if runtime.GOOS == "windows" {
		gcloudCmd = gcloudCmd + ".cmd"
	}

	gcloudCmdArgs := []string{"config", "config-helper",
		"--format=json(configuration.properties.core.project,configuration.properties.core.universe_domain,credential)"}

	gcloudConfig, err := loadGcloudConfig(gcloudCmd, gcloudCmdArgs)
	if err != nil {
		return err
	}

	return c.applyGcloudConfig(gcloudConfig, gcloudCmd, gcloudCmdArgs)
}

func (c *Config) applyGcloudConfig(gcloudConfig *GcloudConfig, gcloudCmd string, gcloudCmdArgs []string) error {
	if c.Project == "" && gcloudConfig.Configuration.Properties.Core.Project != "" {
		log.Printf("gcloud active project is \"%s\"",
			gcloudConfig.Configuration.Properties.Core.Project)
		c.Project = gcloudConfig.Configuration.Properties.Core.Project
	}

	gcloudUD := strings.TrimSpace(gcloudConfig.Configuration.Properties.Core.UniverseDomain)
	if strings.TrimSpace(c.UniverseDomain) == "" && strings.TrimSpace(os.Getenv(universeDomainEnvVar)) == "" && gcloudUD != "" {
		log.Printf("gcloud active universe_domain is \"%s\"", gcloudUD)
		c.UniverseDomain = gcloudUD
	}

	if c.AccessToken == "" && c.Creds == "" && os.Getenv(emulatorHostEnvVar) == "" {
		if strings.TrimSpace(gcloudConfig.Credential.AccessToken) == "" {
			return fmt.Errorf("gcloud configuration did not return an access token")
		}
		credsUD := normalizeUniverseDomain(gcloudUD)
		c.CredsUniverseDomain = credsUD
		c.TokenSource = oauth2.ReuseTokenSource(
			gcloudConfig.Credential.Token(),
			&GcloudCmdTokenSource{
				Command:        gcloudCmd,
				Args:           gcloudCmdArgs,
				UniverseDomain: credsUD,
			})
	}

	return nil
}
