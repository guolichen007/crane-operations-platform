// Package realagent implements the dedicated REAL (EDGE-*) V2 Edge Agent (R-F01 F2).
//
// It is intentionally isolated from edge/agent (V1 simulator):
//   - refuses DRAFT configs with null placeholders or non-EDGE runtime IDs;
//   - never falls back to mock telemetry;
//   - decouples local source acquisition, latest-state cache, reliable persistence, and MQTT publication
//     so network outages or BIRTH failures never stop local collection.
package realagent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"go.yaml.in/yaml/v3"
)

const CurrentConfigSchemaVersion = 1

var (
	ErrInvalidConfig = errors.New("invalid real-agent configuration")
	ErrDraftConfig   = errors.New("DRAFT configuration contains null/placeholder fields and cannot start")
)

type SignalMapping struct {
	SignalCode   string `json:"signalCode" yaml:"signalCode"`
	SourceField  string `json:"sourceField" yaml:"sourceField"`
	ValueKind    string `json:"valueKind" yaml:"valueKind"` // NUMBER | ENUM | BOOL
	ExpectedUnit string `json:"expectedUnit,omitempty" yaml:"expectedUnit,omitempty"`
}

type MeterMapping struct {
	MeterCode    string `json:"meterCode" yaml:"meterCode"`
	PointCode    string `json:"pointCode" yaml:"pointCode"`
	Metric       string `json:"metric" yaml:"metric"`
	ExpectedUnit string `json:"expectedUnit" yaml:"expectedUnit"`
}

type Config struct {
	ConfigSchemaVersion int             `json:"configSchemaVersion" yaml:"configSchemaVersion"`
	Status              string          `json:"status" yaml:"status"` // READY | DRAFT (DRAFT refused)
	SyntheticFixture    bool            `json:"syntheticFixture" yaml:"syntheticFixture"`
	TenantID            *string         `json:"tenantId" yaml:"tenantId"`
	ProjectID           *string         `json:"projectId" yaml:"projectId"`
	AssetDeviceID       *string         `json:"assetDeviceId" yaml:"assetDeviceId"`
	RuntimeDeviceID     *string         `json:"runtimeDeviceId" yaml:"runtimeDeviceId"`
	RuntimeInstanceID   *string         `json:"runtimeInstanceId" yaml:"runtimeInstanceId"`
	SourceNamespace     *string         `json:"sourceNamespace" yaml:"sourceNamespace"`
	BindingRevision     int64           `json:"bindingRevision" yaml:"bindingRevision"`
	ConfigRevision      int64           `json:"configRevision" yaml:"configRevision"`
	AdapterKind         string          `json:"adapterKind" yaml:"adapterKind"` // http_v1_2 (original V1.2) | http_v1_2_ext (extended reliable)
	AdapterVersion      string          `json:"adapterVersion" yaml:"adapterVersion"`
	StoreBackend        string          `json:"storeBackend,omitempty" yaml:"storeBackend,omitempty"` // "" (auto/none when !enableReliable) | sqlite | file
	SourceBaseURL       *string         `json:"sourceBaseUrl" yaml:"sourceBaseUrl"`
	AuthTokenEnv        string          `json:"authTokenEnv,omitempty" yaml:"authTokenEnv,omitempty"`
	BrokerURL           *string         `json:"brokerUrl" yaml:"brokerUrl"`
	CertDir             *string         `json:"certDir" yaml:"certDir"`
	DataDir             *string         `json:"dataDir" yaml:"dataDir"`
	DiskBudgetBytes     int64           `json:"diskBudgetBytes" yaml:"diskBudgetBytes"`
	PollIntervalMs      int             `json:"pollIntervalMs" yaml:"pollIntervalMs"`
	MeterIntervalMs     int             `json:"meterIntervalMs" yaml:"meterIntervalMs"`
	EventIntervalMs     int             `json:"eventIntervalMs" yaml:"eventIntervalMs"`
	HeartbeatIntervalMs int             `json:"heartbeatIntervalMs" yaml:"heartbeatIntervalMs"`
	SnapshotIntervalMs  int             `json:"snapshotIntervalMs" yaml:"snapshotIntervalMs"`
	HTTPTimeoutMs       int             `json:"httpTimeoutMs" yaml:"httpTimeoutMs"`
	MaxResponseBytes    int64           `json:"maxResponseBytes" yaml:"maxResponseBytes"`
	FutureSkewSeconds   int             `json:"futureSkewSeconds" yaml:"futureSkewSeconds"`
	SoftwareVersion     string          `json:"softwareVersion" yaml:"softwareVersion"`
	EnableReliable      bool            `json:"enableReliable" yaml:"enableReliable"`
	Signals             []SignalMapping `json:"signals" yaml:"signals"`
	Meters              []MeterMapping  `json:"meters,omitempty" yaml:"meters,omitempty"`
}

// LoadConfig reads, strictly validates, and hashes a REAL agent configuration file.
func LoadConfig(path string) (Config, string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, "", fmt.Errorf("read config: %w", err)
	}
	if len(b) > 256*1024 {
		return Config{}, "", fmt.Errorf("%w: config file too large", ErrInvalidConfig)
	}
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, "", fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, "", err
	}
	sum := sha256.Sum256(b)
	return cfg, hex.EncodeToString(sum[:]), nil
}

func (c Config) Validate() error {
	if c.ConfigSchemaVersion != CurrentConfigSchemaVersion {
		return fmt.Errorf("%w: configSchemaVersion must be %d", ErrInvalidConfig, CurrentConfigSchemaVersion)
	}
	if strings.EqualFold(c.Status, "DRAFT") {
		return ErrDraftConfig
	}
	if c.Status != "READY" {
		return fmt.Errorf("%w: status must be READY", ErrInvalidConfig)
	}
	reqStr := map[string]*string{
		"tenantId":          c.TenantID,
		"projectId":         c.ProjectID,
		"assetDeviceId":     c.AssetDeviceID,
		"runtimeDeviceId":   c.RuntimeDeviceID,
		"runtimeInstanceId": c.RuntimeInstanceID,
		"sourceNamespace":   c.SourceNamespace,
		"sourceBaseUrl":     c.SourceBaseURL,
		"brokerUrl":         c.BrokerURL,
		"certDir":           c.CertDir,
		"dataDir":           c.DataDir,
	}
	for name, ptr := range reqStr {
		if ptr == nil || strings.TrimSpace(*ptr) == "" {
			return fmt.Errorf("%w: %s is null or empty", ErrDraftConfig, name)
		}
	}
	for name, val := range map[string]string{
		"tenantId":          *c.TenantID,
		"projectId":         *c.ProjectID,
		"assetDeviceId":     *c.AssetDeviceID,
		"runtimeDeviceId":   *c.RuntimeDeviceID,
		"runtimeInstanceId": *c.RuntimeInstanceID,
	} {
		if !contractv2.ValidID(val) {
			return fmt.Errorf("%w: invalid %s", ErrInvalidConfig, name)
		}
	}
	if !strings.HasPrefix(*c.RuntimeDeviceID, "EDGE-") {
		return fmt.Errorf("%w: runtimeDeviceId must start with EDGE- (cannot spoof SIM/TEST as REAL)", ErrInvalidConfig)
	}
	if c.BindingRevision < 1 || c.ConfigRevision < 1 {
		return fmt.Errorf("%w: bindingRevision and configRevision must be >= 1", ErrInvalidConfig)
	}
	if c.AdapterKind != "http_v1_2" && c.AdapterKind != "http_v1_2_ext" {
		return fmt.Errorf("%w: unsupported adapterKind %q (expected http_v1_2 or http_v1_2_ext)", ErrInvalidConfig, c.AdapterKind)
	}
	if c.AdapterKind == "http_v1_2" && c.EnableReliable {
		return fmt.Errorf("%w: original http_v1_2 lacks sourceEpoch/factId/alarm-recovery fields and cannot enable formal reliable M2 ledger (use http_v1_2_ext after site extension)", ErrInvalidConfig)
	}
	if c.StoreBackend != "" && c.StoreBackend != "sqlite" && c.StoreBackend != "file" && c.StoreBackend != "none" {
		return fmt.Errorf("%w: unsupported storeBackend %q (expected sqlite, file, or none)", ErrInvalidConfig, c.StoreBackend)
	}
	if c.EnableReliable && c.StoreBackend == "none" {
		return fmt.Errorf("%w: enableReliable=true cannot use storeBackend=none", ErrInvalidConfig)
	}
	if strings.TrimSpace(c.AdapterVersion) == "" {
		return fmt.Errorf("%w: adapterVersion required", ErrInvalidConfig)
	}
	if err := validateSourceURL(*c.SourceBaseURL); err != nil {
		return err
	}
	bu, err := url.Parse(*c.BrokerURL)
	if err != nil || bu.Scheme != "tls" || bu.Host == "" {
		return fmt.Errorf("%w: brokerUrl must use tls:// scheme", ErrInvalidConfig)
	}
	if c.DiskBudgetBytes < 1024*1024 {
		return fmt.Errorf("%w: diskBudgetBytes must be >= 1MiB", ErrInvalidConfig)
	}
	if c.PollIntervalMs < 200 || c.PollIntervalMs > 60000 {
		return fmt.Errorf("%w: pollIntervalMs out of range [200, 60000]", ErrInvalidConfig)
	}
	if c.HTTPTimeoutMs < 200 || c.HTTPTimeoutMs > 15000 {
		return fmt.Errorf("%w: httpTimeoutMs out of range [200, 15000]", ErrInvalidConfig)
	}
	if c.MaxResponseBytes < 1024 || c.MaxResponseBytes > 1024*1024 {
		return fmt.Errorf("%w: maxResponseBytes out of range [1KiB, 1MiB]", ErrInvalidConfig)
	}
	if len(c.Signals) == 0 {
		return fmt.Errorf("%w: at least one configured signal mapping required", ErrInvalidConfig)
	}
	seenSig := map[string]bool{}
	for _, s := range c.Signals {
		if s.SignalCode == "" || s.SourceField == "" || seenSig[s.SignalCode] {
			return fmt.Errorf("%w: invalid or duplicate signal mapping %q", ErrInvalidConfig, s.SignalCode)
		}
		if s.ValueKind != "NUMBER" && s.ValueKind != "ENUM" && s.ValueKind != "BOOL" {
			return fmt.Errorf("%w: invalid valueKind %q", ErrInvalidConfig, s.ValueKind)
		}
		seenSig[s.SignalCode] = true
	}
	return nil
}

func validateSourceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: invalid sourceBaseUrl", ErrInvalidConfig)
	}
	if u.User != nil {
		return fmt.Errorf("%w: sourceBaseUrl must not embed credentials", ErrInvalidConfig)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		ip := net.ParseIP(host)
		if ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("%w: plain HTTP sourceBaseUrl is only allowed on loopback (use HTTPS across hosts)", ErrInvalidConfig)
	default:
		return fmt.Errorf("%w: sourceBaseUrl must use http (loopback only) or https", ErrInvalidConfig)
	}
}

func (c Config) PollInterval() time.Duration {
	return time.Duration(c.PollIntervalMs) * time.Millisecond
}
func (c Config) MeterInterval() time.Duration {
	if c.MeterIntervalMs <= 0 {
		return 60 * time.Second
	}
	return time.Duration(c.MeterIntervalMs) * time.Millisecond
}
func (c Config) EventInterval() time.Duration {
	if c.EventIntervalMs <= 0 {
		return time.Second
	}
	return time.Duration(c.EventIntervalMs) * time.Millisecond
}
func (c Config) HeartbeatInterval() time.Duration {
	if c.HeartbeatIntervalMs <= 0 {
		return 15 * time.Second
	}
	return time.Duration(c.HeartbeatIntervalMs) * time.Millisecond
}
func (c Config) SnapshotInterval() time.Duration {
	if c.SnapshotIntervalMs <= 0 {
		return 2 * time.Second
	}
	return time.Duration(c.SnapshotIntervalMs) * time.Millisecond
}
func (c Config) HTTPTimeout() time.Duration { return time.Duration(c.HTTPTimeoutMs) * time.Millisecond }
func (c Config) FutureSkewTolerance() time.Duration {
	if c.FutureSkewSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.FutureSkewSeconds) * time.Second
}
