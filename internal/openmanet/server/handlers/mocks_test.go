package handlers_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/digineo/go-uci/v2"
	"github.com/godbus/dbus/v5"
	_ "github.com/mattn/go-sqlite3"
	"github.com/mdlayher/wifi"
	coveragev1 "github.com/openmanet/openmanetd/internal/api/openmanet/coverage/v1"
	weatherv1 "github.com/openmanet/openmanetd/internal/api/openmanet/weather/v1"
	"github.com/openmanet/openmanetd/internal/blos"
	"github.com/openmanet/openmanetd/internal/bluetooth"
	"github.com/openmanet/openmanetd/internal/chanmig"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/database/models"
	"github.com/openmanet/openmanetd/internal/gpsd"
	"github.com/openmanet/openmanetd/internal/hardware"
	"github.com/openmanet/openmanetd/internal/jamdetect"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/openmanet/openmanetd/internal/pathsel"
	"github.com/openmanet/openmanetd/internal/radiogate"
	"github.com/openmanet/openmanetd/internal/scanner"
	"github.com/openmanet/openmanetd/internal/scanner/aircraft"
	"github.com/openmanet/openmanetd/internal/scanner/sites"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
)

// ── fakeBLOSManager ────────────────────────────────────────────────────────────

// fakeBLOSManager implements blos.BLOSLifecycle for handler tests.
type fakeBLOSManager struct {
	mu                      sync.Mutex
	running                 bool
	enableErr               error
	enableCalls             int
	configureAndEnableErr   error
	configureAndEnableCalls int
	disableCalls            int
	statusCalls             int

	status         *ipnstate.Status
	prefs          *ipn.Prefs
	prefsErr       error
	connectedSince time.Time
	rxBps          float64
	txBps          float64
	rxTotal        uint64
	txTotal        uint64
	listeners      map[uint64]func(blos.Event)
	nextListenerID uint64
	droppedCount   uint64
}

func (f *fakeBLOSManager) ConfigureAndEnable(_ context.Context, _ string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.configureAndEnableCalls++

	if f.configureAndEnableErr != nil {
		return f.configureAndEnableErr
	}

	f.running = true

	return nil
}

func (f *fakeBLOSManager) Enable(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.enableCalls++

	if f.enableErr != nil {
		return f.enableErr
	}

	f.running = true

	return nil
}

func (f *fakeBLOSManager) Disable() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.disableCalls++
	f.running = false
}

func (f *fakeBLOSManager) IsRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.running
}

func (f *fakeBLOSManager) getConfigureAndEnableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.configureAndEnableCalls
}

func (f *fakeBLOSManager) getEnableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enableCalls
}

func (f *fakeBLOSManager) getDisableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.disableCalls
}

func (f *fakeBLOSManager) Status() *ipnstate.Status {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.statusCalls++

	return f.status
}

func (f *fakeBLOSManager) getStatusCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.statusCalls
}

func (f *fakeBLOSManager) Prefs(_ context.Context) (*ipn.Prefs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.prefsErr != nil {
		return nil, f.prefsErr
	}

	return f.prefs, nil
}

func (f *fakeBLOSManager) RateWindow(_ time.Duration) (float64, float64, uint64, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.rxBps, f.txBps, f.rxTotal, f.txTotal
}

func (f *fakeBLOSManager) ConnectedSince() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.connectedSince
}

func (f *fakeBLOSManager) AddEventListener(fn func(blos.Event)) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listeners == nil {
		f.listeners = make(map[uint64]func(blos.Event))
	}

	f.nextListenerID++
	id := f.nextListenerID
	f.listeners[id] = fn

	return id
}

func (f *fakeBLOSManager) RemoveEventListener(id uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.listeners, id)
}

func (f *fakeBLOSManager) NoteEventDropped() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.droppedCount++
}

func (f *fakeBLOSManager) EventsDropped() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.droppedCount
}

// ── fakeCommsManager ───────────────────────────────────────────────────────────

// fakeCommsManager implements comms.CommsLifecycle for handler tests.
type fakeCommsManager struct {
	mu           sync.Mutex
	running      bool
	enableErr    error
	onDisable    func() // runs once, during the next Disable
	enableCalls  int
	disableCalls int
}

func (f *fakeCommsManager) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.enableCalls++

	if f.enableErr != nil {
		return f.enableErr
	}

	f.running = true

	return nil
}

func (f *fakeCommsManager) Disable() {
	if stop := f.takeOnDisable(); stop != nil {
		stop()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.disableCalls++
	f.running = false
}

func (f *fakeCommsManager) takeOnDisable() func() {
	f.mu.Lock()
	defer f.mu.Unlock()

	stop := f.onDisable
	f.onDisable = nil

	return stop
}

func (f *fakeCommsManager) IsRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.running
}

func (f *fakeCommsManager) State() comms.State { return comms.StateOff }

func (f *fakeCommsManager) getEnableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enableCalls
}

func (f *fakeCommsManager) getDisableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.disableCalls
}

// ── fakeWireless ────────────────────────────────────────────────────────────

// fakeWireless implements mgmt.WirelessProvider for use in tests.
type fakeWireless struct {
	interfaces    []*wifi.Interface
	interfacesErr error

	meshInterfaces    []*wifi.Interface
	meshInterfacesErr error

	stationInfo        []*wifi.StationInfo
	stationInfoByIface map[string][]*wifi.StationInfo // per-interface station info
	stationInfoErr     error
}

func (f *fakeWireless) Interfaces() ([]*wifi.Interface, error) {
	return f.interfaces, f.interfacesErr
}

func (f *fakeWireless) GetMeshInterfaces() ([]*wifi.Interface, error) {
	return f.meshInterfaces, f.meshInterfacesErr
}

func (f *fakeWireless) StationInfo(iface *wifi.Interface) ([]*wifi.StationInfo, error) {
	if f.stationInfoByIface != nil {
		if stations, ok := f.stationInfoByIface[iface.Name]; ok {
			return stations, f.stationInfoErr
		}
	}

	return f.stationInfo, f.stationInfoErr
}

// ── helper constructors ──────────────────────────────────────────────────────

// makeInterface creates a wifi.Interface with fields useful in tests.
func makeInterface(name string, ifType wifi.InterfaceType) *wifi.Interface {
	mac, _ := net.ParseMAC("aa:bb:cc:dd:ee:ff")

	return &wifi.Interface{
		Index:        1,
		Name:         name,
		HardwareAddr: mac,
		PHY:          0,
		Device:       1,
		Type:         ifType,
		Frequency:    2412,
		ChannelWidth: 20,
	}
}

// makeStation creates a wifi.StationInfo for use in tests.
func makeStation(macStr string, signal int) *wifi.StationInfo {
	mac, _ := net.ParseMAC(macStr)

	return &wifi.StationInfo{
		HardwareAddr:    mac,
		Signal:          signal,
		SignalAverage:   signal,
		TransmitBitrate: 54000,
	}
}

// makeStationWithRate creates a wifi.StationInfo carrying nl80211 rate
// attributes for both directions.
func makeStationWithRate(macStr string, signal int, tx, rx wifi.RateInfo) *wifi.StationInfo {
	st := makeStation(macStr, signal)
	st.TransmitRateInfo = tx
	st.ReceiveRateInfo = rx
	st.TransmitBitrate = tx.Bitrate
	st.ReceiveBitrate = rx.Bitrate

	return st
}

// ── fakeGNSSProvider ────────────────────────────────────────────────────────

type fakeGNSSProvider struct {
	mu              sync.Mutex
	position        gpsd.PositionReport
	satelliteReport gpsd.SatelliteReport
}

func (f *fakeGNSSProvider) GetPosition() gpsd.PositionReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.position
}

func (f *fakeGNSSProvider) GetSatelliteReport() gpsd.SatelliteReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.satelliteReport
}

// ── fakeAudioMixer ────────────────────────────────────────────────────────

// fakeAudioMixer is a hand-written fake for handlers.AudioMixer.
type fakeAudioMixer struct {
	mu         sync.Mutex
	state      alsa.State
	stateErr   error
	applyErr   error
	applyCalls []alsa.Update
}

func (f *fakeAudioMixer) State(_ context.Context) (alsa.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.stateErr != nil {
		return alsa.State{}, f.stateErr
	}

	return f.state, nil
}

func (f *fakeAudioMixer) Apply(_ context.Context, u alsa.Update) (alsa.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.applyCalls = append(f.applyCalls, u)

	if f.applyErr != nil {
		return alsa.State{}, f.applyErr
	}

	return f.state, nil
}

func (f *fakeAudioMixer) getApplyCalls() []alsa.Update {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]alsa.Update, len(f.applyCalls))
	copy(out, f.applyCalls)

	return out
}

// ── fakeLinkProbe ─────────────────────────────────────────────────────────

// fakeLinkProbe drives a linkwatch.Watcher in handler tests: probe reports a
// settable neighbour count and now is a settable clock for Deps.Now.
type fakeLinkProbe struct {
	mu        sync.Mutex // protects the fields below
	t         time.Time
	neighbors int
}

func newFakeLinkProbe() *fakeLinkProbe {
	return &fakeLinkProbe{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (f *fakeLinkProbe) probe(time.Duration) (linkwatch.Counts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return linkwatch.Counts{Neighbors: f.neighbors, Reachable: f.neighbors}, nil
}

func (f *fakeLinkProbe) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.t
}

func (f *fakeLinkProbe) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.t = f.t.Add(d)
}

func (f *fakeLinkProbe) setNeighbors(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.neighbors = n
}

// ── in-memory SQLite DB helper ───────────────────────────────────────────────

const schemaSQL = `
CREATE TABLE IF NOT EXISTS mesh_nodes (
  mac_addr       text PRIMARY KEY NOT NULL,
  hostname       text NOT NULL,
  ip_addr        text NOT NULL,
  latitude       real,
  longitude      real,
  altitude       real,
  uci_dhcp_start integer,
  uci_dhcp_limit integer,
  created_at     timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at     timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS coverage_cells (
  cell_m          integer NOT NULL,
  cell_row        integer NOT NULL,
  cell_col        integer NOT NULL,
  samples         integer NOT NULL,
  no_link_samples integer NOT NULL,
  signal_dbm      real NOT NULL,
  max_links       integer NOT NULL,
  first_seen      timestamp NOT NULL,
  last_seen       timestamp NOT NULL,
  PRIMARY KEY (cell_m, cell_row, cell_col)
);`

// newTestDB opens an in-memory SQLite database, applies the schema, and returns
// a *models.Queries ready for use. The database is closed when the test ends.
func newTestDB(t *testing.T) *models.Queries {
	t.Helper()

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}

	t.Cleanup(func() { db.Close() })

	if _, err = db.Exec(schemaSQL); err != nil {
		t.Fatalf("apply schema: %v", err)
	}

	return models.New(db)
}

// ── fakeHardwareManager ─────────────────────────────────────────────────────

// fakeHardwareManager implements handlers.HardwareManager.
type fakeHardwareManager struct {
	mu           sync.Mutex // protects the fields below
	status       hardware.Status
	events       []hardware.Event
	subs         []chan struct{}
	subscribeErr error
	controlErr   error
	gnssAt       time.Time
	lastCaller   string
	lastRadio    hardware.Radio
	lastLimit    int
	powerCalls   int
	rfCalls      int
	recoverCalls int
	gnssCalls    int
	cancels      int
	lastOn       bool
}

func (f *fakeHardwareManager) Status() hardware.Status {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.status
}

func (f *fakeHardwareManager) Events(limit int, r hardware.Radio) []hardware.Event {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lastLimit, f.lastRadio = limit, r

	return append([]hardware.Event(nil), f.events...)
}

func (f *fakeHardwareManager) Subscribe() (<-chan struct{}, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.subscribeErr != nil {
		return nil, nil, f.subscribeErr
	}

	ch := make(chan struct{}, 1)
	f.subs = append(f.subs, ch)

	return ch, func() {
		f.mu.Lock()
		f.cancels++
		f.mu.Unlock()
	}, nil
}

// setStatus replaces the status and notifies every subscriber.
func (f *fakeHardwareManager) setStatus(st hardware.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.status = st

	for _, ch := range f.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (f *fakeHardwareManager) radioStatus(r hardware.Radio) hardware.RadioStatus {
	return hardware.RadioStatus{Radio: r, State: hardware.StateUp}
}

func (f *fakeHardwareManager) SetRadioPower(r hardware.Radio, on bool, caller string) (hardware.RadioStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.powerCalls++
	f.lastRadio, f.lastOn, f.lastCaller = r, on, caller

	return f.radioStatus(r), f.controlErr
}

func (f *fakeHardwareManager) SetRFDisable(r hardware.Radio, disabled bool, caller string) (hardware.RadioStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rfCalls++
	f.lastRadio, f.lastOn, f.lastCaller = r, disabled, caller

	return f.radioStatus(r), f.controlErr
}

func (f *fakeHardwareManager) Recover(r hardware.Radio, caller string) (hardware.RadioStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.recoverCalls++
	f.lastRadio, f.lastCaller = r, caller

	return f.radioStatus(r), f.controlErr
}

func (f *fakeHardwareManager) ResetGNSS(caller string) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.gnssCalls++
	f.lastCaller = caller

	return f.gnssAt, f.controlErr
}

// calls returns power, rf, recover and gnss call counts.
func (f *fakeHardwareManager) calls() (power, rf, recov, gnss int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.powerCalls, f.rfCalls, f.recoverCalls, f.gnssCalls
}

func (f *fakeHardwareManager) last() (r hardware.Radio, on bool, caller string, limit int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.lastRadio, f.lastOn, f.lastCaller, f.lastLimit
}

func (f *fakeHardwareManager) getCancels() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cancels
}

func (f *fakeHardwareManager) subscriberCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.subs)
}

// ── fakeRadioCapacityGate ─────────────────────────────────────────────────────

// fakeWeatherStations serves a scripted station list.
type fakeWeatherStations struct {
	mu       sync.Mutex
	enabled  bool
	stations []*weatherv1.WeatherStation
	calls    int
}

func (f *fakeWeatherStations) SensorEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enabled
}

func (f *fakeWeatherStations) Stations() []*weatherv1.WeatherStation {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++

	return f.stations
}

func (f *fakeWeatherStations) getCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// fakeRadioCapacityGate implements handlers.RadioCapacityGate: it records
// every request and returns evaluateErr.
type fakeRadioCapacityGate struct {
	evaluateErr error
	requests    []radiogate.Request
	mu          sync.Mutex
}

func (f *fakeRadioCapacityGate) Evaluate(_ context.Context, req radiogate.Request) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests = append(f.requests, req)

	return f.evaluateErr
}

func (f *fakeRadioCapacityGate) getRequests() []radiogate.Request {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]radiogate.Request(nil), f.requests...)
}

// ── failingSectionsReader ─────────────────────────────────────────────────────

// failingSectionsReader wraps fakeConfigReader and fails GetSections for
// one section type.
type failingSectionsReader struct {
	*fakeConfigReader
	failType string
}

func (f *failingSectionsReader) GetSections(config, secType string) ([]string, error) {
	if secType == f.failType {
		return nil, errors.New("uci: list " + secType + " failed")
	}

	return f.fakeConfigReader.GetSections(config, secType)
}

// ── RadioService fakes ────────────────────────────────────────────────────────

// fakeRadioCapacityView implements handlers.RadioCapacityView.
type fakeRadioCapacityView struct {
	mu          sync.Mutex // protects the fields below
	mode        radiogate.Mode
	records     []radiogate.Record
	recentCalls int
}

func (f *fakeRadioCapacityView) CurrentMode() radiogate.Mode {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.mode
}

func (f *fakeRadioCapacityView) Recent() []radiogate.Record {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.recentCalls++

	return append([]radiogate.Record(nil), f.records...)
}

func (f *fakeRadioCapacityView) getRecentCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.recentCalls
}

// fakeRadioInventory implements handlers.RadioInventory.
type fakeRadioInventory struct {
	mu           sync.Mutex // protects the fields below
	inv          radiogate.Inventory
	inventoryErr error
	calls        int
}

func (f *fakeRadioInventory) Inventory(_ context.Context) (radiogate.Inventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	if f.inventoryErr != nil {
		return radiogate.Inventory{}, f.inventoryErr
	}

	return f.inv, nil
}

func (f *fakeRadioInventory) getCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// fakePathDecisionLister implements handlers.PathDecisionLister and
// records the arguments of the last call.
type fakePathDecisionLister struct {
	mu        sync.Mutex // protects the fields below
	decisions []pathsel.Decision
	lastDest  string
	lastClass pathsel.Class
	lastLimit int
	calls     int
}

func (f *fakePathDecisionLister) Decisions(dest string, class pathsel.Class, limit int) []pathsel.Decision {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	f.lastDest, f.lastClass, f.lastLimit = dest, class, limit

	return append([]pathsel.Decision(nil), f.decisions...)
}

func (f *fakePathDecisionLister) lastArgs() (string, pathsel.Class, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.lastDest, f.lastClass, f.lastLimit, f.calls
}

// ── Channel migration ─────────────────────────────────────────────────────────

// fakeChannelMigrator implements handlers.ChannelMigrator.
type fakeChannelMigrator struct {
	mu              sync.Mutex // protects the fields below
	snap            chanmig.Snapshot
	proposed        chanmig.SignedPlan
	proposeErr      error
	lastAssignments []chanmig.Assignment
	lastLead        time.Duration
	proposeCalls    int
}

func (f *fakeChannelMigrator) Snapshot() chanmig.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.snap
}

func (f *fakeChannelMigrator) Propose(_ context.Context, as []chanmig.Assignment, lead time.Duration) (chanmig.SignedPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.proposeCalls++

	f.lastAssignments = append([]chanmig.Assignment(nil), as...)
	f.lastLead = lead

	if f.proposeErr != nil {
		return chanmig.SignedPlan{}, f.proposeErr
	}

	return f.proposed, nil
}

func (f *fakeChannelMigrator) lastProposal() ([]chanmig.Assignment, time.Duration, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.lastAssignments, f.lastLead, f.proposeCalls
}

// chanmigTestNow is the fixed clock of the channel-migration node fakes.
func chanmigTestNow() time.Time { return time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC) }

// fakeChanmigClock is a fixed, disciplined clock.
type fakeChanmigClock struct{}

func (fakeChanmigClock) Now() time.Time { return chanmigTestNow() }
func (fakeChanmigClock) Synced() bool   { return true }

// fakeChanmigIO stands in for the transport, radio and plan store of a
// real chanmig.Node; it accepts everything and records the last save.
type fakeChanmigIO struct {
	mu      sync.Mutex // protects the fields below
	records [][]byte
}

func (f *fakeChanmigIO) Broadcast(context.Context, chanmig.Band, []byte) error { return nil }
func (f *fakeChanmigIO) SetChannel(context.Context, chanmig.Assignment) error  { return nil }

func (f *fakeChanmigIO) Load(context.Context) ([][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.records, nil
}

func (f *fakeChanmigIO) Save(_ context.Context, records [][]byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.records = records

	return nil
}

// chanmigTestKey is the deterministic plan-authority key of the tests.
func chanmigTestKey() ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
}

// newTestChanmigNode returns a started chanmig.Node managing HaLow
// (allowed 1, 2, 3 at 1 MHz) and 5 GHz (36 and 44 at 80 MHz), mesh 0x0E1A,
// node ID 7. A coordinator holds the signer for chanmigTestKey.
func newTestChanmigNode(t *testing.T, coordinator bool) *chanmig.Node {
	t.Helper()

	key := chanmigTestKey()

	pub, ok := key.Public().(ed25519.PublicKey)
	require.True(t, ok)

	verifier, err := chanmig.NewVerifier(0x0E1A, pub)
	require.NoError(t, err)

	halow := func(ch uint16) chanmig.Assignment {
		return chanmig.Assignment{Band: chanmig.BandHaLow, Channel: ch, WidthMHz: 1}
	}
	wifi5 := func(ch uint16) chanmig.Assignment {
		return chanmig.Assignment{Band: chanmig.Band5G, Channel: ch, WidthMHz: 80}
	}

	io := &fakeChanmigIO{}
	cfg := chanmig.Config{
		Clock:     fakeChanmigClock{},
		Transport: io,
		Radio:     io,
		Store:     io,
		Verifier:  verifier,
		Log:       zerolog.Nop(),
		Bands: []chanmig.BandConfig{
			{Initial: halow(1), Allowed: []chanmig.Assignment{halow(1), halow(2), halow(3)}},
			{Initial: wifi5(36), Allowed: []chanmig.Assignment{wifi5(36), wifi5(44)}},
		},
		Timing: chanmig.DefaultTiming(),
		ID:     7,
	}

	if coordinator {
		cfg.Signer, err = chanmig.NewSigner(7, key)
		require.NoError(t, err)
	}

	node, err := chanmig.New(cfg)
	require.NoError(t, err)
	require.NoError(t, node.Start(t.Context()))

	return node
}

// fakeChanmigTrust implements handlers.ChanmigTrust.
type fakeChanmigTrust struct {
	mu         sync.Mutex // protects the fields below
	trust      handlers.JoinTrust
	installed  []handlers.JoinTrust
	trustErr   error
	installErr error
	enabled    bool
}

func (f *fakeChanmigTrust) JoinTrust() (handlers.JoinTrust, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.trustErr != nil {
		return handlers.JoinTrust{}, false, f.trustErr
	}

	return f.trust, f.enabled, nil
}

func (f *fakeChanmigTrust) InstallJoinTrust(t handlers.JoinTrust) (handlers.JoinTrustResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.installed = append(f.installed, t)

	if f.installErr != nil {
		return handlers.JoinTrustResult{KeyFile: "/fake"}, f.installErr
	}

	return handlers.JoinTrustResult{KeyFile: "/fake", KeysWritten: true}, nil
}

func (f *fakeChanmigTrust) installs() []handlers.JoinTrust {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]handlers.JoinTrust(nil), f.installed...)
}

// ── fakeScannerManager ────────────────────────────────────────────────────────

// fakeScannerManager is a canned handlers.ScannerManager.
type fakeScannerManager struct {
	mu        sync.Mutex
	enabled   bool
	status    scanner.Status
	aircraft  []aircraft.Aircraft
	feeds     []aircraft.FeedStatus
	now       time.Time
	sites     []sites.Site
	sitesErr  error
	reference scanner.Position
	grants    []scanner.Grant
	events    chan scanner.Event
	subErr    error
	applied   []config.ScannerConfig
	cancels   int
	conv      scanner.ConventionalStatus
	audio     chan scanner.AudioFrame
	audioErr  error
	audioKeys []string
	// audioCancels counts SubscribeAudio cancels.
	audioCancels int
}

func (f *fakeScannerManager) Conventional() scanner.ConventionalStatus {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.conv
}

func (f *fakeScannerManager) SubscribeAudio(key string) (<-chan scanner.AudioFrame, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.audioKeys = append(f.audioKeys, key)

	if f.audioErr != nil {
		return nil, nil, f.audioErr
	}

	return f.audio, func() {
		f.mu.Lock()
		defer f.mu.Unlock()

		f.audioCancels++
	}, nil
}

func (f *fakeScannerManager) getAudioCancels() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.audioCancels
}

func (f *fakeScannerManager) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enabled
}

func (f *fakeScannerManager) Status() scanner.Status {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.status
}

func (f *fakeScannerManager) Aircraft(dst []aircraft.Aircraft, _ bool) ([]aircraft.Aircraft, []aircraft.FeedStatus, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append(dst[:0], f.aircraft...), f.feeds, f.now
}

func (f *fakeScannerManager) Sites() ([]sites.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.sites == nil && f.sitesErr == nil {
		return sites.Table()
	}

	return f.sites, f.sitesErr
}

func (f *fakeScannerManager) Reference() scanner.Position {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.reference
}

func (f *fakeScannerManager) Grants(limit int) ([]scanner.Grant, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	g := f.grants
	if limit > 0 && limit < len(g) {
		g = g[:limit]
	}

	return g, 128
}

func (f *fakeScannerManager) Subscribe() (<-chan scanner.Event, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.subErr != nil {
		return nil, nil, f.subErr
	}

	return f.events, func() {
		f.mu.Lock()
		defer f.mu.Unlock()

		f.cancels++
	}, nil
}

func (f *fakeScannerManager) Apply(cfg config.ScannerConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.applied = append(f.applied, cfg)
	f.enabled = cfg.Enable
}

func (f *fakeScannerManager) getApplied() []config.ScannerConfig {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]config.ScannerConfig(nil), f.applied...)
}

func (f *fakeScannerManager) getCancels() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cancels
}

// fakeScannerConfigStore is an in-memory handlers.ScannerConfigStore.
type fakeScannerConfigStore struct {
	mu         sync.Mutex
	cfg        config.ScannerConfig
	persistErr error
	persisted  []config.ScannerSettings
}

func (f *fakeScannerConfigStore) GetScanner() config.ScannerConfig {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.cfg
}

func (f *fakeScannerConfigStore) PersistScannerConfig(s config.ScannerSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.persistErr != nil {
		return f.persistErr
	}

	f.persisted = append(f.persisted, s)
	f.cfg.Enable, f.cfg.Mode, f.cfg.ManualSite, f.cfg.States = s.Enable, s.Mode, s.ManualSite, s.States
	f.cfg.HysteresisKm = s.HysteresisKm
	f.cfg.PositionStaleAfter, f.cfg.AircraftStaleAfter, f.cfg.DecodeStaleAfter =
		s.PositionStaleAfter, s.AircraftStaleAfter, s.DecodeStaleAfter

	return nil
}

func (f *fakeScannerConfigStore) getPersisted() []config.ScannerSettings {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]config.ScannerSettings(nil), f.persisted...)
}

// diskWirelessReader mirrors the production reader's cache refresh on a real
// temporary UCI tree, allowing RPC tests to exercise whole-file persistence.
type diskWirelessReader struct{ uci.Tree }

func (r *diskWirelessReader) ReloadConfig() error {
	r.Revert("mesh11sd")

	if err := r.LoadConfig("wireless", true); err != nil {
		return fmt.Errorf("reload wireless fixture: %w", err)
	}

	r.Revert("network")

	return nil
}

// fakeJamSource is a jamdetect.Source for one 5 GHz radio whose counters
// advance by the deltas passed to step.
type fakeJamSource struct {
	mu     sync.Mutex
	survey jamdetect.Survey
}

func (f *fakeJamSource) step(noise int, active, busy, rx, tx uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s := &f.survey
	s.FreqMHz, s.InUse = 5180, true
	s.NoiseDBm, s.HasNoise = noise, true
	s.HasActive, s.HasBusy, s.HasRx, s.HasTx = true, true, true, true
	s.ActiveMs += active
	s.BusyMs += busy
	s.RxMs += rx
	s.TxMs += tx
}

func (f *fakeJamSource) Radios(context.Context) ([]jamdetect.Radio, error) {
	return []jamdetect.Radio{{Ifname: "phy1-mesh0", PHY: "phy1"}}, nil
}

func (f *fakeJamSource) Survey(context.Context, string) ([]jamdetect.Survey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return []jamdetect.Survey{f.survey}, nil
}

// newJamDetector returns a detector over a fakeJamSource and a function
// that feeds it n healthy (false) or jammed (true) samples.
func newJamDetector(t *testing.T) (*jamdetect.Detector, func(jammed bool, n int)) {
	t.Helper()

	src := &fakeJamSource{}
	now := time.Date(2026, 11, 7, 1, 0, 0, 0, time.UTC)

	var mu sync.Mutex

	det := jamdetect.New(jamdetect.Options{
		Log:      zerolog.Nop(),
		Source:   src,
		Identity: func() (string, string) { return "02:00:00:00:00:01", "mast-1" },
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()

			return now
		},
	})

	feed := func(jammed bool, n int) {
		for range n {
			if jammed {
				src.step(-80, 5000, 4000, 400, 100)
			} else {
				src.step(-92, 5000, 1500, 1200, 200)
			}

			mu.Lock()
			now = now.Add(5 * time.Second)
			mu.Unlock()

			det.Sample(context.Background())
		}
	}

	return det, feed
}

// fakeCoverageMap serves fixed coverage reports.
type fakeCoverageMap struct {
	mu     sync.Mutex
	local  *coveragev1.CoverageReport
	remote []*coveragev1.CoverageReport
	calls  int
}

func (f *fakeCoverageMap) Local() *coveragev1.CoverageReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++

	return f.local
}

func (f *fakeCoverageMap) Remote() []*coveragev1.CoverageReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.remote
}

func (f *fakeCoverageMap) getCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

type fakeBluetoothManager struct {
	mu     sync.Mutex
	status bluetooth.Status
	calls  []string
	err    error
}

func (f *fakeBluetoothManager) recordBluetooth(action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, action)

	return f.err
}
func (f *fakeBluetoothManager) Status(context.Context) (bluetooth.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.status, f.err
}
func (f *fakeBluetoothManager) Begin(_ context.Context, path dbus.ObjectPath) error {
	return f.recordBluetooth("begin:" + string(path))
}
func (f *fakeBluetoothManager) Discover(_ context.Context, d time.Duration) error {
	return f.recordBluetooth("discover:" + d.String())
}
func (f *fakeBluetoothManager) Connect(_ context.Context, path dbus.ObjectPath) error {
	return f.recordBluetooth("connect:" + string(path))
}
func (f *fakeBluetoothManager) Activate(context.Context) error { return f.recordBluetooth("activate") }
func (f *fakeBluetoothManager) Disconnect(context.Context) error {
	return f.recordBluetooth("disconnect")
}
func (f *fakeBluetoothManager) Off(context.Context) error      { return f.recordBluetooth("off") }
func (f *fakeBluetoothManager) Forget(context.Context) error   { return f.recordBluetooth("forget") }
func (f *fakeBluetoothManager) TestTone(context.Context) error { return f.recordBluetooth("tone") }
func (f *fakeBluetoothManager) SetAutoEnable(_ context.Context, enabled bool) error {
	return f.recordBluetooth(fmt.Sprintf("auto:%t", enabled))
}
func (f *fakeBluetoothManager) BluetoothCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.calls...)
}
