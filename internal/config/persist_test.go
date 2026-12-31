package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupTestConfigFromYAML creates a Config backed by a temp YAML file.
// It does NOT start the file watcher to avoid race conditions in tests.
func setupTestConfigFromYAML(t *testing.T, yamlContent string) *Config {
	t.Helper()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yml")

	root, err := os.OpenRoot(tmpDir)
	require.NoError(t, err)
	require.NoError(t, root.WriteFile("config.yml", []byte(yamlContent), 0o600))
	require.NoError(t, root.Close())

	v := viper.New()
	v.SetConfigFile(cfgPath)

	err = v.ReadInConfig()
	require.NoError(t, err)

	return NewWithoutWatch(v)
}

func TestPersistBLOSConfig_EnableInExistingFile(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
blos:
  enable: false
`)

	require.False(t, cfg.GetEnableBLOS())

	err := cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	// Verify in-memory state updated
	assert.True(t, cfg.GetEnableBLOS())

	// Verify file updated
	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(data), "enable: true")
}

func TestPersistBLOSConfig_DisableInExistingFile(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
blos:
  enable: true
`)

	require.True(t, cfg.GetEnableBLOS())

	err := cfg.PersistBLOSConfig(false)
	require.NoError(t, err)

	assert.False(t, cfg.GetEnableBLOS())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(data), "enable: false")
}

func TestPersistBLOSConfig_CreatesBLOSSection(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
logLevel: info
comms:
  enable: false
`)

	err := cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	assert.True(t, cfg.GetEnableBLOS())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "blos")
	assert.Contains(t, content, "enable: true")
}

func TestPersistBLOSConfig_PreservesOtherKeys(t *testing.T) {
	yamlContent := `logLevel: info
gnss:
  enable: true
  sendAsExternalGNSSSource:
    sendAsNMEA: true
    sendAsCoT: true
alfred:
  dataTypes:
    gateway: true
    node: true
    addressReservation: true
blos:
  enable: false
comms:
  enable: false
  protocol: rtp
  debug: true
`
	cfg := setupTestConfigFromYAML(t, yamlContent)

	err := cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)

	// BLOS updated
	assert.True(t, cfg.GetEnableBLOS())

	// Other keys preserved
	assert.Contains(t, content, "logLevel: info")
	assert.Contains(t, content, "protocol: rtp")
	assert.Contains(t, content, "sendAsNMEA: true")
	assert.Contains(t, content, "gateway: true")

	// Comms should still be disabled
	assert.False(t, cfg.GetCommsEnable())
}

func TestPersistBLOSConfig_PreservesComments(t *testing.T) {
	yamlContent := `# Main config
logLevel: info
blos:
  # Whether BLOS is enabled
  enable: false
comms:
  enable: false
`
	cfg := setupTestConfigFromYAML(t, yamlContent)

	err := cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)

	assert.Contains(t, content, "# Main config")
	assert.Contains(t, content, "# Whether BLOS is enabled")
}

func TestPersistBLOSConfig_UpdatesInMemoryState(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
blos:
  enable: false
`)

	assert.False(t, cfg.GetEnableBLOS())

	err := cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	// In-memory state should be updated immediately
	assert.True(t, cfg.GetEnableBLOS())
	assert.True(t, cfg.BLOSEnabled())

	// Toggle back
	err = cfg.PersistBLOSConfig(false)
	require.NoError(t, err)

	assert.False(t, cfg.GetEnableBLOS())
	assert.False(t, cfg.BLOSEnabled())
}

func TestPersistBLOSConfig_NonExistentFile(t *testing.T) {
	v := viper.New()
	// Don't set a config file, so ConfigFileUsed() returns ""
	cfg := &Config{
		v:                 v,
		onChangeCallbacks: make([]func(*Config), 0),
	}

	err := cfg.PersistBLOSConfig(true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config file path configured")
}

func TestPersistBLOSConfig_Idempotent(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
blos:
  enable: false
`)

	// Enable twice
	err := cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	err = cfg.PersistBLOSConfig(true)
	require.NoError(t, err)

	assert.True(t, cfg.GetEnableBLOS())

	// Verify file doesn't have duplicate keys
	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Equal(t, 1, strings.Count(content, "enable:"),
		"should have exactly one enable key under blos")
}

// ── PersistCommsConfig ────────────────────────────────────────────────────────

func TestPersistCommsConfig_EnableWithControlSource(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
comms:
  enable: false
  controlSource: openvlm
`)

	require.False(t, cfg.GetCommsEnable())
	require.Equal(t, "openvlm", cfg.GetCommsControlSource())

	err := cfg.PersistCommsConfig(true, "web", nil)
	require.NoError(t, err)

	assert.True(t, cfg.GetCommsEnable())
	assert.Equal(t, "web", cfg.GetCommsControlSource())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "enable: true")
	assert.Contains(t, content, "controlSource: web")
}

func TestPersistCommsConfig_Disable(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
comms:
  enable: true
  controlSource: nanoptt
`)

	err := cfg.PersistCommsConfig(false, "openvlm", nil)
	require.NoError(t, err)

	assert.False(t, cfg.GetCommsEnable())
	assert.Equal(t, "openvlm", cfg.GetCommsControlSource())
}

func TestPersistCommsConfig_AllControlSources(t *testing.T) {
	for _, src := range []string{"openvlm", "nanoptt", "web"} {
		src := src
		t.Run(src, func(t *testing.T) {
			cfg := setupTestConfigFromYAML(t, `
comms:
  enable: false
  controlSource: openvlm
`)
			err := cfg.PersistCommsConfig(true, src, nil)
			require.NoError(t, err)
			assert.Equal(t, src, cfg.GetCommsControlSource())
		})
	}
}

func TestPersistCommsConfig_CreatesCommsSection(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
logLevel: info
blos:
  enable: false
`)

	err := cfg.PersistCommsConfig(true, "web", nil)
	require.NoError(t, err)

	assert.True(t, cfg.GetCommsEnable())
	assert.Equal(t, "web", cfg.GetCommsControlSource())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "comms:")
	assert.Contains(t, content, "enable: true")
	assert.Contains(t, content, "controlSource: web")
}

func TestPersistCommsConfig_PreservesOtherKeys(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `logLevel: info
blos:
  enable: true
comms:
  enable: false
  controlSource: openvlm
  protocol: rtp
  debug: true
`)

	err := cfg.PersistCommsConfig(true, "nanoptt", nil)
	require.NoError(t, err)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "logLevel: info")
	assert.Contains(t, content, "protocol: rtp")
	assert.Contains(t, content, "debug: true")
	assert.True(t, cfg.GetEnableBLOS(), "BLOS should still be enabled")
}

func TestPersistCommsConfig_PreservesComments(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `# Main config
logLevel: info
comms:
  # Whether comms is enabled
  enable: false
  controlSource: openvlm
`)

	err := cfg.PersistCommsConfig(true, "web", nil)
	require.NoError(t, err)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "# Main config")
	assert.Contains(t, content, "# Whether comms is enabled")
}

func TestPersistCommsConfig_Idempotent(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
comms:
  enable: false
  controlSource: openvlm
`)

	err := cfg.PersistCommsConfig(true, "web", nil)
	require.NoError(t, err)

	err = cfg.PersistCommsConfig(true, "web", nil)
	require.NoError(t, err)

	assert.True(t, cfg.GetCommsEnable())
	assert.Equal(t, "web", cfg.GetCommsControlSource())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Equal(t, 1, strings.Count(content, "enable:"),
		"should have exactly one enable key under comms")
	assert.Equal(t, 1, strings.Count(content, "controlSource:"),
		"should have exactly one controlSource key under comms")
}

func TestPersistCommsConfig_NonExistentFile(t *testing.T) {
	v := viper.New()
	cfg := &Config{
		v:                 v,
		onChangeCallbacks: make([]func(*Config), 0),
	}

	err := cfg.PersistCommsConfig(true, "openvlm", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config file path configured")
}

// ── Concurrency tests ───────────────────────────────��────────────────────────

func TestPersistConfig_ConcurrentDifferentSubsystems(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `blos:
  enable: false
comms:
  enable: false
  controlSource: openvlm
gnss:
  enable: false
  sendAsExternalGNSSSource:
    sendAsNMEA: false
    sendAsCoT: false
    cotUID: ""
`)

	var wg sync.WaitGroup

	wg.Add(3)

	go func() {
		defer wg.Done()

		for i := 0; i < 10; i++ {
			_ = cfg.PersistBLOSConfig(true)
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < 10; i++ {
			_ = cfg.PersistCommsConfig(true, "web", nil)
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < 10; i++ {
			_ = cfg.PersistGNSSConfig(true, true, true, "uid", "internal")
		}
	}()

	wg.Wait()

	// All three subsystems should be enabled in memory
	assert.True(t, cfg.GetEnableBLOS(), "BLOS should be enabled")
	assert.True(t, cfg.GetCommsEnable(), "Comms should be enabled")
	assert.True(t, cfg.GetEnableGNSS(), "GNSS should be enabled")

	// Verify on-disk YAML has all three enabled and parses cleanly
	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "blos:")
	assert.Contains(t, content, "comms:")
	assert.Contains(t, content, "gnss:")
}

func TestPersistBLOSConfig_ConcurrentSameSubsystem(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `blos:
  enable: false
`)

	var wg sync.WaitGroup

	for i := 0; i < 10; i++ {
		wg.Add(1)

		enable := i%2 == 0

		go func() {
			defer wg.Done()

			for j := 0; j < 10; j++ {
				_ = cfg.PersistBLOSConfig(enable)
			}
		}()
	}

	wg.Wait()

	// Verify disk and memory are consistent
	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	memEnabled := cfg.GetEnableBLOS()

	if memEnabled {
		assert.Contains(t, content, "enable: true")
	} else {
		assert.Contains(t, content, "enable: false")
	}
}

func TestPersistBLOSConfig_FileWriteError(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `blos:
  enable: false
`)

	makeReadOnly(t, cfg.GetConfigFilePath())

	err := cfg.PersistBLOSConfig(true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config file")

	// In-memory state should be unchanged
	assert.False(t, cfg.GetEnableBLOS())
}

// ── PersistSetupAndAuth ──────────────────────────────────────────────────────

func TestPersistSetupAndAuth_FlipsBothInExistingFile(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
setup:
  enabled: true
  complete: false
auth:
  enable: false
`)

	require.True(t, cfg.GetSetupEnabled())
	require.False(t, cfg.GetSetupComplete())
	require.False(t, cfg.GetAuthEnable())

	err := cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	// In-memory state for both keys updated together
	assert.True(t, cfg.GetSetupComplete())
	assert.True(t, cfg.GetAuthEnable())
	// setup.enabled is operator-managed and must NOT be touched
	assert.True(t, cfg.GetSetupEnabled())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "complete: true")
	assert.Contains(t, content, "enable: true")
	// setup.enabled preserved
	assert.Contains(t, content, "enabled: true")
}

func TestPersistSetupAndAuth_TogglesBothBackOff(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
setup:
  enabled: true
  complete: true
auth:
  enable: true
`)

	require.True(t, cfg.GetSetupComplete())
	require.True(t, cfg.GetAuthEnable())

	err := cfg.PersistSetupAndAuth(false, false)
	require.NoError(t, err)

	assert.False(t, cfg.GetSetupComplete())
	assert.False(t, cfg.GetAuthEnable())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "complete: false")
	// Both setup.enabled (true) and auth.enable (false) should be present.
	assert.Contains(t, content, "enabled: true")
	assert.Contains(t, content, "enable: false")
}

func TestPersistSetupAndAuth_CreatesMissingSections(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
logLevel: info
blos:
  enable: false
`)

	err := cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	assert.True(t, cfg.GetSetupComplete())
	assert.True(t, cfg.GetAuthEnable())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "setup:")
	assert.Contains(t, content, "complete: true")
	assert.Contains(t, content, "auth:")
	assert.Contains(t, content, "enable: true")
}

func TestPersistSetupAndAuth_PreservesOtherKeys(t *testing.T) {
	yamlContent := `# Top-level config
logLevel: info
gnss:
  enable: true
  sendAsExternalGNSSSource:
    sendAsNMEA: true
blos:
  enable: true
comms:
  enable: true
  protocol: rtp
setup:
  enabled: true
  complete: false
auth:
  enable: false
  pamService: login
`
	cfg := setupTestConfigFromYAML(t, yamlContent)

	err := cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)

	assert.Contains(t, content, "# Top-level config")
	assert.Contains(t, content, "logLevel: info")
	assert.Contains(t, content, "protocol: rtp")
	assert.Contains(t, content, "sendAsNMEA: true")
	assert.Contains(t, content, "pamService: login")

	// Other subsystems untouched in memory
	assert.True(t, cfg.GetEnableBLOS())
	assert.True(t, cfg.GetCommsEnable())
	assert.True(t, cfg.GetEnableGNSS())
	assert.Equal(t, "login", cfg.GetAuthPAMService())
}

// ── PersistSetupReset ───────────────────────────────────────────────────────

// TestPersistSetupReset_StockConfigReopensWizard pins the GHO-75 fix: a
// stock config.yml never mentions setup.enabled, so it resolves to
// DefaultSetupEnabled (false). The reset must write setup.enabled=true or
// the wizard stays behind its kill switch.
func TestPersistSetupReset_StockConfigReopensWizard(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
logLevel: info
blos:
  enable: false
`)

	require.False(t, cfg.GetSetupEnabled(), "precondition: stock config has the wizard disabled")
	require.True(t, cfg.GetAuthEnable(), "precondition: stock config has auth on")

	require.NoError(t, cfg.PersistSetupReset())

	assert.True(t, cfg.GetSetupEnabled())
	assert.False(t, cfg.GetSetupComplete())
	assert.False(t, cfg.GetAuthEnable())

	// Re-read from disk with a fresh viper to prove the write is durable.
	v := viper.New()
	v.SetConfigFile(cfg.GetConfigFilePath())
	require.NoError(t, v.ReadInConfig())

	reloaded := NewWithoutWatch(v)
	assert.True(t, reloaded.GetSetupEnabled())
	assert.False(t, reloaded.GetSetupComplete())
	assert.False(t, reloaded.GetAuthEnable())
	assert.False(t, reloaded.GetEnableBLOS(), "unrelated keys survive the reset")
}

func TestPersistSetupReset_FlipsCompletedNode(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `# operator config
setup:
  # kill switch
  enabled: false
  complete: true
auth:
  enable: true
  pamService: login
`)

	require.NoError(t, cfg.PersistSetupReset())

	assert.True(t, cfg.GetSetupEnabled())
	assert.False(t, cfg.GetSetupComplete())
	assert.False(t, cfg.GetAuthEnable())
	assert.Equal(t, "login", cfg.GetAuthPAMService())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "# operator config")
	assert.Contains(t, content, "# kill switch")
	assert.Contains(t, content, "enabled: true")
	assert.Contains(t, content, "complete: false")
	assert.Contains(t, content, "enable: false")
	assert.NotContains(t, content, "enabled: false")
}

func TestPersistSetupReset_NoConfigFile(t *testing.T) {
	cfg := NewWithoutWatch(viper.New())

	err := cfg.PersistSetupReset()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config file path configured")
}

func TestPersistSetupAndAuth_PreservesComments(t *testing.T) {
	yamlContent := `# Main config
setup:
  # operator-controlled kill switch
  enabled: true
  complete: false
auth:
  # session-based authentication
  enable: false
`
	cfg := setupTestConfigFromYAML(t, yamlContent)

	err := cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "# Main config")
	assert.Contains(t, content, "# operator-controlled kill switch")
	assert.Contains(t, content, "# session-based authentication")
}

func TestPersistSetupAndAuth_Idempotent(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
setup:
  enabled: true
  complete: false
auth:
  enable: false
`)

	err := cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	err = cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	assert.True(t, cfg.GetSetupComplete())
	assert.True(t, cfg.GetAuthEnable())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	// Exactly one complete: under setup, one enable: under auth, one enabled: under setup.
	assert.Equal(t, 1, strings.Count(content, "complete:"),
		"should have exactly one complete key under setup")
	assert.Equal(t, 1, strings.Count(content, "enabled:"),
		"should have exactly one enabled key under setup")
	// `enable:` appears once for auth (and would also appear under blos/comms if those
	// sections existed in this fixture — they don't, so exactly one).
	assert.Equal(t, 1, strings.Count(content, "enable:"),
		"should have exactly one enable key under auth")
}

func TestPersistSetupAndAuth_NonExistentFile(t *testing.T) {
	v := viper.New()
	cfg := &Config{
		v:                 v,
		onChangeCallbacks: make([]func(*Config), 0),
	}

	err := cfg.PersistSetupAndAuth(true, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config file path configured")
}

func TestPersistSetupAndAuth_FileWriteError_AtomicMemory(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `setup:
  enabled: true
  complete: false
auth:
  enable: false
`)

	makeReadOnly(t, cfg.GetConfigFilePath())

	err := cfg.PersistSetupAndAuth(true, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config file")

	// Critical invariant: a failed write must not flip either flag in memory.
	// If only one flipped, the device could end up with auth on but setup
	// not marked complete (or vice versa) — exactly the half-state this
	// helper exists to prevent.
	assert.False(t, cfg.GetSetupComplete(), "setup.complete must not flip on write error")
	assert.False(t, cfg.GetAuthEnable(), "auth.enable must not flip on write error")
}

func TestPersistSetupAndAuth_DoesNotTouchSetupEnabled(t *testing.T) {
	// setup.enabled is operator-managed — the wizard handler must never
	// change it, only setup.complete. This guards that contract.
	cfg := setupTestConfigFromYAML(t, `setup:
  enabled: true
  complete: false
auth:
  enable: false
`)

	err := cfg.PersistSetupAndAuth(true, true)
	require.NoError(t, err)

	// In-memory: setup.enabled stays as the operator set it.
	assert.True(t, cfg.GetSetupEnabled())

	// On disk too.
	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	assert.Contains(t, string(data), "enabled: true")
}

func TestPersistSetupAndAuth_ConcurrentWithOtherSubsystems(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `blos:
  enable: false
comms:
  enable: false
  controlSource: openvlm
setup:
  enabled: true
  complete: false
auth:
  enable: false
`)

	var wg sync.WaitGroup

	wg.Add(3)

	go func() {
		defer wg.Done()

		for i := 0; i < 10; i++ {
			_ = cfg.PersistBLOSConfig(true)
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < 10; i++ {
			_ = cfg.PersistCommsConfig(true, "web", nil)
		}
	}()

	go func() {
		defer wg.Done()

		for i := 0; i < 10; i++ {
			_ = cfg.PersistSetupAndAuth(true, true)
		}
	}()

	wg.Wait()

	assert.True(t, cfg.GetEnableBLOS())
	assert.True(t, cfg.GetCommsEnable())
	assert.True(t, cfg.GetSetupComplete())
	assert.True(t, cfg.GetAuthEnable())

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "blos:")
	assert.Contains(t, content, "comms:")
	assert.Contains(t, content, "setup:")
	assert.Contains(t, content, "auth:")
}

func TestPersistChanmigMeshIDIfUnset_writesWhenUnset(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
# operator comment
chanmig:
  enable: false
blos:
  enable: true
`)

	wrote, err := cfg.PersistChanmigMeshIDIfUnset(3)
	require.NoError(t, err)
	assert.True(t, wrote)
	assert.Equal(t, uint64(3), cfg.GetChanmig().MeshID)

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(data), "meshId: 3")
	assert.Contains(t, string(data), "# operator comment")
	assert.True(t, cfg.GetEnableBLOS(), "other keys are preserved")

	reread := rereadConfig(t, cfg.GetConfigFilePath())
	assert.Equal(t, uint64(3), reread.GetChanmig().MeshID)
}

func TestPersistChanmigMeshIDIfUnset_createsSectionAndKeepsLargeIDs(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
blos:
  enable: false
`)

	const id = uint64(18446744073709551000)

	wrote, err := cfg.PersistChanmigMeshIDIfUnset(id)
	require.NoError(t, err)
	assert.True(t, wrote)
	assert.Equal(t, id, cfg.GetChanmig().MeshID)

	reread := rereadConfig(t, cfg.GetConfigFilePath())
	assert.Equal(t, id, reread.GetChanmig().MeshID)
}

func TestPersistChanmigMeshIDIfUnset_keepsExistingID(t *testing.T) {
	cfg := setupTestConfigFromYAML(t, `
chanmig:
  meshId: 9
`)

	before, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	wrote, err := cfg.PersistChanmigMeshIDIfUnset(3)
	require.NoError(t, err)
	assert.False(t, wrote)
	assert.Equal(t, uint64(9), cfg.GetChanmig().MeshID)

	after, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, before, after, "the file is not rewritten")
}

func TestPersistChanmigMeshIDIfUnset_noConfigFile(t *testing.T) {
	cfg := NewWithoutWatch(viper.New())

	wrote, err := cfg.PersistChanmigMeshIDIfUnset(3)
	require.Error(t, err)
	assert.False(t, wrote)
}

// rereadConfig loads a fresh Config from path, as a restart would.
func rereadConfig(t *testing.T, path string) *Config {
	t.Helper()

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	return NewWithoutWatch(v)
}

// makeReadOnly chmods path to 0444 so writing the config file fails. Root
// (or CAP_DAC_OVERRIDE) writes through file modes, so when a write probe
// still succeeds the test is skipped rather than failing for the wrong
// reason; run it as a normal user to cover the write-error path.
func makeReadOnly(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Chmod(path, 0o444))

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return
	}

	require.NoError(t, f.Close())
	t.Skip("chmod 0444 does not block writes for this user (root or CAP_DAC_OVERRIDE); run as a non-root user")
}
