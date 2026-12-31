package openmanet

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand"
	"net/http"
	_ "net/http/pprof" //nolint:gosec
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/common-nighthawk/go-figure"
	"github.com/openmanet/openmanetd/internal/auth"
	batmanadv "github.com/openmanet/openmanetd/internal/batman-adv"
	"github.com/openmanet/openmanetd/internal/blos"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/database"
	"github.com/openmanet/openmanetd/internal/database/models"
	"github.com/openmanet/openmanetd/internal/frontend"
	"github.com/openmanet/openmanetd/internal/gpsd"
	"github.com/openmanet/openmanetd/internal/hardware"
	"github.com/openmanet/openmanetd/internal/instrumentation"
	"github.com/openmanet/openmanetd/internal/jamdetect"
	"github.com/openmanet/openmanetd/internal/logs"
	"github.com/openmanet/openmanetd/internal/mgmt"
	"github.com/openmanet/openmanetd/internal/network"
	"github.com/openmanet/openmanetd/internal/openmanet/server"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/openmanet/openmanetd/internal/scanner"
	"github.com/openmanet/openmanetd/internal/scanner/conventional"
	"github.com/openmanet/openmanetd/internal/scanner/p25mon"
	"github.com/openmanet/openmanetd/internal/system"
	"github.com/openmanet/openmanetd/internal/sysupgrade"
	"github.com/openmanet/openmanetd/internal/terminal"
	"github.com/openmanet/openmanetd/internal/util/board"
	"github.com/openmanet/openmanetd/internal/util/logger"
	"github.com/openmanet/openmanetd/internal/wireless"
	"github.com/rs/zerolog"
)

func Start(staticFS fs.FS) {
	var (
		ctx, cancel = context.WithCancel(context.Background())
		banner      = figure.NewFigure("OpenMANET", "big", true)
		c           = make(chan os.Signal, 1)
		log         = logger.InitLogging(ctx) // reads viper, so before config.New
		cfg         = config.New(nil)
		gps         *gpsd.GPSService
		manager     *mgmt.ManagementConfig
	)

	banner.Print()
	applyRuntimeTuning(cfg, log)

	// Built before comms: the link watcher reads this cache, and Start runs
	// one synchronous refresh so the cache is warm before the first Enable.
	// BatctlSnapshotter owns one background goroutine that refreshes the
	// outputs of batctl oj / nj / mj / gwj plus /tmp/bat-hosts every 5s.
	// Every RPC handler that used to fork batctl per-request now reads from
	// the shared cache via the snapshotter's typed accessors.
	batctlSnapshotter := handlers.NewBatctlSnapshotter(
		logger.GetLogger("batctl-snapshot"),
		cfg.GetAlfredBatInterface(),
		handlers.DefaultBatctlSnapshotInterval,
	)
	batctlSnapshotter.Start(ctx)

	// Create Comms manager (always, so the API handler can use it even if comms is currently disabled)
	mixerVol := &alsa.Volume{
		Log: logger.GetLogger("alsa-mixer"),
		Names: alsa.NamesFromOverrides(
			cfg.GetCommsAudioSpeakerControl(),
			cfg.GetCommsAudioMicControl(),
			cfg.GetCommsAudioAGCControl(),
		),
	}
	commsManager := comms.NewCommsManager(cfg, logger.GetLogger("comms"), mixerVol)
	// The probe must be set before the first Enable, or that run has no watcher.
	commsManager.SetLinkProbe(newLinkProbe(batctlSnapshotter))

	// Set before the first Enable too, or that run has no token for the radio device. The
	// servers go by the same settings. They keep the login as it is now, so this does too.
	authEnabled := cfg.GetAuthEnable()
	roapiTokenFile := prepareRoapiToken(commsManager, cfg.GetConfigFilePath(), authEnabled,
		cfg.GetCommsRoapiRequireToken, logger.GetLogger("comms"))

	bluetoothManager, stopBluetooth := startConfiguredBluetooth(ctx, commsManager, cfg, logger.GetLogger("bluetooth"))

	if board.CommsSupported() && cfg.GetCommsEnable() {
		if err := commsManager.Enable(); err != nil {
			log.Error().Err(err).Msg("Failed to enable comms module")
		}
	} else if !board.CommsSupported() {
		log.Warn().Msg("Current board does not support Comms features; skipping initialization of comms module")
	}

	// Establish database connection
	db, err := database.NewConnection(ctx, logger.GetLogger("database"), cfg.GetDBFile())
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to connect to database")
	}

	if cfg.GetResetDBOnStart() {
		err = resetDBOnStart(ctx, db, logger.GetLogger("database"))
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to reset database on start")
		}
	}

	if cfg.GetEnableGNSS() && board.GNSSsupoorted() {
		// Initialize and start GNSS module
		gps, err = gpsd.NewGPSService(logger.GetLogger("gps"), cfg)
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to initialize GPS service")
		}
	}

	// Initialize and start management module
	if cfg.GetAlfredEnable() {
		manager, err = mgmt.NewManager(mgmt.ManagementConfig{
			Log:                        logger.GetLogger("mgmt"),
			GPS:                        gps,
			AlfredMode:                 cfg.GetAlfredMode(),
			IFace:                      cfg.GetMeshNetInterface(),
			BatInterface:               cfg.GetAlfredBatInterface(),
			SocketPath:                 cfg.GetAlfredSocketPath(),
			GatewayDataType:            cfg.GetAlfredDataTypeGateway(),
			NodeDataType:               cfg.GetAlfredDataTypeNode(),
			PositionDataType:           cfg.GetAlfredDataTypePosition(),
			AddressReservationDataType: cfg.GetAlfredDataTypeAddressReservation(),
			MeshNeighborsDataType:      cfg.GetAlfredDataTypeMeshNeighbors(),
			BatmanMulticastForceflood:  cfg.GetBatmanMulticastForceflood(),
			NodeExpiry:                 cfg.GetAlfredNodeExpiry(),
			DB:                         db,
		})
		if err != nil {
			log.Fatal().Err(err).Msg("Failed to initialize management workers")
		}

		manager.Start(ctx)
	} else {
		log.Info().Msg("Alfred integration disabled; skipping management workers")
	}

	// Clear the batman-adv hosts file on startup
	// to remove any stale entries
	// Stale entries can cause issues with name resolution for nodes that have changed IPs
	// This can also cause issues with gateway selection if the stale entry is for a gateway node
	err = batmanadv.ClearBatHosts()
	if err != nil {
		log.Error().Err(err).Msg("Error clearing batman-adv hosts file on startup")
	}

	// The snapshotter's first refresh ran before the clear above, so its
	// cache holds the stale hosts file. Ask for a fresh one now instead of
	// waiting for the next tick.
	batctlSnapshotter.RequestRefresh()

	// Create BLOS manager (always, so the API handler can use it even if BLOS is currently disabled)
	blosManager := blos.NewBLOSManager(cfg, logger.GetLogger("blos"))

	// Construct the sysupgrade manager early so the instrumentation
	// worker can register its snapshotter alongside comms/blos. The
	// manager spawns no background goroutines on construction; the
	// only goroutine it owns is the per-upgrade one created on
	// StartUpgrade.
	sysupgradeMgr := newSysupgradeManager(cfg, log)

	// One TTL-bounded wireless cache serves both the API handlers and
	// the instrumentation snapshotter, so the snapshot adds no netlink
	// polling of its own. manager is nil when alfred is disabled.
	wifiProvider := buildWifiProvider(manager)

	// Wire the instrumentation snapshot registry and conditionally spawn
	// the periodic worker. The registry is always constructed (cheap) but
	// the worker goroutine is only started when the config flag is true,
	// so a disabled deployment pays nothing beyond the adapter structs.
	// The hardware manager owns one step goroutine bound to ctx. It is nil
	// when hardware.enable is false.
	hwManager := startHardwareManager(ctx, cfg)

	// Jamming detection (GHO-93): reads every radio's channel survey,
	// flags sudden noise-floor and unexplained busy-time jumps, and shares
	// reports over alfred. On by default; read-only. One goroutine bound
	// to ctx. nil when jamdetect.enable is false.
	jamDetector := startJamdetect(ctx, cfg, manager, gps, log)

	startInstrumentationWorker(ctx, cfg, blosManager, sysupgradeMgr, mixerVol, wifiProvider, hwManager, jamDetector, log)

	// SystemSnapshotter refreshes /proc/uptime, /proc/meminfo,
	// /proc/loadavg, /overlay, and service PID files every 2s. Each
	// Dashboard.GetDashboardStatus RPC used to re-open all of those
	// synchronously; now they are read once per cycle and served from
	// the cache to every concurrent caller.
	sysSnapshotter := handlers.NewSystemSnapshotter(
		logger.GetLogger("system-snapshot"),
		&system.LinuxSysInfo{},
		&system.InitDServiceChecker{},
		system.DefaultMonitoredServices(),
		handlers.DefaultSystemSnapshotInterval,
	)
	sysSnapshotter.Start(ctx)

	// The topology provider enriches the cached originator list with
	// bat-hosts + self-MAC + hop derivation for the RPC handler. Because
	// the snapshotter implements OriginatorProvider, the `batctl oj` call
	// is shared with every other handler.
	meshOrigProvider := &batmanadv.BatctlOriginatorTopologyProvider{
		Originators: batctlSnapshotter,
	}

	// Start the mesh-topology delta tracker. The tracker keeps a rolling
	// snapshot ring so the MeshTopologyService.GetMeshTopologyDelta RPC
	// can return churn metrics without re-shelling out per call. Exits
	// on ctx cancellation.
	meshDeltaTracker := handlers.NewDeltaTracker(
		logger.GetLogger("mesh-delta"),
		batctlSnapshotter,
		batctlSnapshotter,
		time.Duration(cfg.GetMeshTopologyDeltaSampleInterval())*time.Second,
		cfg.GetMeshTopologyMaxDeltaSamples(),
	)
	meshDeltaTracker.Start(ctx)

	// Mesh-neighbors gossip snapshotter: consumes MeshNeighbors records
	// published by every node's mgmt.MeshNeighborsWorker and caches them
	// for the topology handler's gossip-aware classifier. Shares the
	// Alfred client opened by the management module so we don't open a
	// second connection to the socket.
	meshNeighborsSnap := startMeshNeighborsSnapshotter(ctx, cfg, manager)

	// Channel migration (chanmig) rides the management module's alfred
	// client. Off by default: with chanmig.enable false nothing is built
	// and no radio is touched. When on, it owns one tick loop and one
	// alfred poll loop, both bound to ctx and joined by waitChanmig.
	chanmigSvc := startChanmig(ctx, cfg, manager, log)

	// Scanner (GHO-53): aircraft.json merge, receiver ownership, nearest
	// P25 site, control-channel decoding and talkgroup history.
	// Constructed always so the API can enable it at runtime. With
	// scanner.enable false (the default) the manager owns no goroutine and
	// the P25 monitor's one goroutine idles without touching a receiver.
	scannerMgr, scannerMonDone := newScannerManager(ctx, cfg, gps)

	// Weather stations: polls the sensor wired to this node (weather.
	// sensor.enable, normally a mast) and lists every station the mesh
	// shares over alfred. One goroutine bound to ctx.
	weatherMon, weatherDone := startWeather(ctx, cfg, manager, gps, log)

	// Set up session-based authentication when enabled.
	var (
		sessionStore  *auth.SessionStore
		authenticator auth.Authenticator
	)

	if authEnabled {
		sessionStore = auth.NewSessionStore(
			time.Duration(cfg.GetAuthSessionMaxAgeSecs())*time.Second,
			cfg.GetAuthSessionMaxSize(),
		)
		sessionStore.StartCleanup(ctx, 5*time.Minute)

		authenticator = &auth.PAMAuthenticator{ServiceName: cfg.GetAuthPAMService()}
		log.Info().Str("pamService", cfg.GetAuthPAMService()).Msg("authentication enabled")
	}

	// Start API Server
	interfaceProvider := &network.NetlinkInterfaceProvider{}

	// Setup wizard wiring: shared UCI reader (production wraps the
	// default go-uci tree, so all nine wizard configs are addressed
	// through one reader). The snapshotter captures the raw file
	// contents of /etc/config/{wireless,network,dhcp,firewall,system,
	// mesh11sd,umdns,openmanetd,luci} before phase 3 runs and restores them atomically on
	// any failure between phases 3 and 12. The post-bricking
	// restructure makes this load-bearing: without it, a phase-12
	// commit failure leaves the device with a half-applied wizard
	// state on disk that bricks the next boot.
	setupReader := network.NewUCIWirelessConfigReader()
	setupSnapshotter := newWizardSnapshotter(setupReader)
	setupRNG := rand.New(rand.NewSource(time.Now().UnixNano()))

	apiServer := server.APIServer{
		Cfg:                   cfg,
		Log:                   logger.GetLogger("api"),
		DB:                    db,
		GPS:                   gps,
		BLOSManager:           blosManager,
		Tailscale:             blosManager,
		CommsManager:          commsManager,
		Mixer:                 mixerVol,
		MeshDeltaTracker:      meshDeltaTracker,
		MeshOrigProvider:      meshOrigProvider,
		MeshVisProvider:       batctlSnapshotter,
		MeshNeighborsProvider: meshNeighborsSnap,
		BatctlSnapshotter:     batctlSnapshotter,
		SystemSnapshotter:     sysSnapshotter,
		Logread:               &logs.LogreadProvider{},
		Dmesg:                 &logs.DmesgProvider{},
		Interfaces:            interfaceProvider,
		DHCP: &network.UCIDHCPConfigProvider{
			DHCPReader:    network.NewUCIDHCPConfigReader(),
			NetworkReader: network.NewUCINetworkConfigReader(),
		},
		Leases: &network.UbusLeaseProvider{
			Executor: &network.DefaultUbusExecutor{},
		},
		SessionStore:        sessionStore,
		Authenticator:       authenticator,
		Sysupgrade:          sysupgradeMgr,
		AuthEnabled:         authEnabled,
		RoapiToken:          roapiTokenFile.Token,
		SetupUCIReader:      setupReader,
		SetupSnapshotter:    setupSnapshotter,
		SetupPasswordSetter: &auth.ChpasswdSetter{},
		SetupHostnameSetter: &handlers.DefaultHostnameSetter{Reader: setupReader},
		SetupReloader:       &system.InitDReloader{},
		SetupRNG:            setupRNG,
	}

	// buildWifiProvider returns nil when the manager is absent or its
	// nl80211 client failed to initialize; both consumers then stay
	// unset (name-based interface classification, no wifi handlers)
	// instead of dereferencing a nil WirelessConfig. Reading the
	// classifier through the cache also folds its Interfaces() walk
	// into the one the handlers already share.
	apiServer.Hardware = hardwareAPI(hwManager)
	apiServer.Chanmig = chanmigAPI(chanmigSvc)
	apiServer.Scanner = scannerMgr
	apiServer.Weather = weatherAPI(weatherMon)

	apiServer.JamDetector = jamDetectorAPI(jamDetector)

	// Coverage map (GHO-94): how well this node hears the mesh at each
	// spot it visits, saved to the database and shared over alfred. The
	// ATAK feed records and draws it; CoverageService serves it to the app.
	covMap := newCoverageMap(ctx, cfg, coverageStore(db), alfredClient(manager), logger.GetLogger("coverage"))
	apiServer.Coverage = covMap.api()

	if wifiProvider != nil {
		apiServer.Wifi = wifiProvider
		interfaceProvider.WifiInterfaces = wifiProvider.Interfaces
	}

	apiServer.BluetoothManager = bluetoothManager

	api := server.NewAPIServer(apiServer)

	// ATAK feed (GHO-94): this node, its mesh links, aircraft and jamming
	// as CoT on the ATAK SA multicast group, for every phone on the mesh.
	takDone := startTAKFeed(ctx, cfg, gps, db, api, scannerMgr, jamDetector, covMap, weatherMon, logger.GetLogger("takfeed"))

	log.Info().Msg("OpenMANETd API Server starting on port 8087")

	if cfg.BLOSEnabled() && board.BLOSsupported() {
		if err := blosManager.Enable(context.Background()); err != nil {
			log.Fatal().Err(err).Msg("Failed to initialize BLOS module")
		}
	}

	// Wait for interrupt signal to gracefully shutdown the application
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)

	// Start the API server in a goroutine so it doesn't block
	go func() {
		if err := api.ApiServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("API Server failed")
		}
	}()

	termMgr := buildTerminalManager(cfg, log)

	frontendServer := frontend.NewFrontendServer(ctx, cfg, staticFS, sessionStore, authEnabled, termMgr)

	go func() {
		if err := frontendServer.Run(ctx); err != nil {
			log.Error().Err(err).Msg("Frontend Server failed")
		}
	}()

	// Block until we receive an interrupt signal, then gracefully shutdown.
	<-c

	// Cancel context to signal all context-aware goroutines (mgmt workers, hub, etc.)
	cancel()

	_ = stopAPI(api, commsManager)

	// The feed reads the database; let it exit before closing it.
	<-takDone

	_ = database.CloseConnection()

	stopBluetooth()
	commsManager.Disable()
	blosManager.Disable()

	waitHardwareManager(hwManager, log)
	waitChanmig(chanmigSvc, log)
	scannerMgr.Disable()
	<-scannerMonDone

	<-weatherDone

	if cfg.GetEnableGNSS() {
		gps.Close()
	}

	log.Info().Msg("Exiting OpenMANETd")
	os.Exit(0)
}

// newSysupgradeManager builds the firmware-update manager from config.
// The GitHub releases repository and the online-check switch are read
// once here; changing them requires a daemon restart.
func newSysupgradeManager(cfg *config.Config, log zerolog.Logger) *sysupgrade.Manager {
	releasesRepo := cfg.GetSysupgradeReleasesRepo()
	if rejected := cfg.GetSysupgradeReleasesRepoRejected(); rejected != "" {
		log.Warn().
			Str("configured", rejected).
			Str("fallback", releasesRepo).
			Msg("sysupgrade.releasesRepo is not a valid GitHub owner/name slug; using default")
	}

	onlineCheck := cfg.GetSysupgradeOnlineCheck()
	if !onlineCheck {
		log.Info().Msg("sysupgrade online release check disabled; manual image upload only")
	}

	return sysupgrade.NewManager(sysupgrade.Options{
		Log:                 logger.GetLogger("sysupgrade"),
		Repo:                releasesRepo,
		Board:               handlers.NewCachedBoardProvider(&handlers.DefaultBoardProvider{}),
		Firmware:            handlers.NewCachedFirmwareProvider(&system.OpenWrtFirmwareProvider{}),
		SysInfo:             &system.LinuxSysInfo{},
		Capable:             &system.LinuxSysupgradeCapabilityProvider{},
		Cache:               sysupgrade.NewDiskCache("/var/lib/openmanetd/sysupgrade-releases.json"),
		Releases:            &sysupgrade.GitHubReleasesClient{Repo: releasesRepo, Log: logger.GetLogger("sysupgrade-github")},
		Runner:              &sysupgrade.ExecSysupgradeRunner{},
		FactoryReset:        &sysupgrade.ExecFactoryResetRunner{},
		FactoryResetCapable: &system.LinuxFactoryResetCapabilityProvider{},
		DownloadDir:         "/tmp/openmanetd/sysupgrade",
		PersistentLogDir:    "/etc/openmanetd/sysupgrade",
		DisableOnlineCheck:  !onlineCheck,
	})
}

// prepareRoapiToken returns the file with the radio device's access token. Each time that
// comms starts ROAPI, it logs whether devices need the token, and has it loaded if they do.
// They do while both the login is on and required says so.
// The file is made then, not before. It lies next to the config file. Without a config file
// there is no place for it, and devices that need a token are refused.
func prepareRoapiToken(c interface{ SetRoapiPrepare(func() error) }, configPath string, authEnabled bool, required func() bool, log zerolog.Logger) *auth.TokenFile {
	token := &auth.TokenFile{}
	if configPath != "" {
		token.Path = filepath.Join(filepath.Dir(configPath), "roapi.token")
	}

	c.SetRoapiPrepare(func() error {
		if !authEnabled || !required() {
			log.Info().Msg("comms: Radio over API is on; devices connect without an access token")

			return nil
		}

		if err := token.Ensure(); err != nil {
			return fmt.Errorf("prepare the access token: %w", err)
		}

		log.Info().Str("file", token.Path).Msg("comms: Radio over API is on; devices need the access token")

		return nil
	})

	return token
}

// stopAPI gives the calls that are open 10 s to end. It ends a ROAPI session first,
// because the open stream would take all of that time.
func stopAPI(api interface{ Stop(context.Context) error }, c comms.CommsLifecycle) error {
	// The engine that runs counts, not the setting, which may have changed since.
	if comms.Default().Roapi() != nil {
		c.Disable()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := api.Stop(ctx); err != nil {
		return fmt.Errorf("stop the API server: %w", err)
	}

	return nil
}

// startInstrumentationWorker constructs the instrumentation snapshot
// registry, registers the comms, BLOS, sysupgrade, wireless, hardware and jamdetect
// adapters, and starts the periodic worker goroutine when the config
// flag is enabled. The registry itself is cheap; only the worker has
// runtime cost. Errors during setup are logged but never fatal — a
// misconfigured snapshot subsystem must not prevent the daemon from
// serving traffic.
func startInstrumentationWorker(ctx context.Context, cfg *config.Config, blosManager *blos.BLOSManager, sysupgradeMgr *sysupgrade.Manager, mixerVol *alsa.Volume, wifiProvider *handlers.CachedWirelessProvider, hwManager *hardware.Manager, jamDetector *jamdetect.Detector, log zerolog.Logger) {
	if !cfg.GetInstrumentationEnable() {
		return
	}

	instrLog := logger.GetLogger("instrumentation")

	hostname, err := os.Hostname()
	if err != nil {
		instrLog.Warn().Err(err).Msg("instrumentation: failed to read hostname; leaving empty")

		hostname = ""
	}

	reg := instrumentation.NewRegistry(instrumentation.Options{
		Log:      instrLog,
		Version:  "", // populated from build metadata when available
		Hostname: hostname,
	})

	if err = reg.Register("comms", &comms.CommsSnapshotter{}); err != nil {
		log.Error().Err(err).Msg("instrumentation: failed to register comms snapshotter")

		return
	}

	if err = reg.Register("audio_mixer", &alsa.MixerSnapshotter{V: mixerVol}); err != nil {
		log.Error().Err(err).Msg("instrumentation: failed to register audio mixer snapshotter")

		return
	}

	if err = reg.Register("blos", &blos.BLOSSnapshotter{Manager: blosManager}); err != nil {
		log.Error().Err(err).Msg("instrumentation: failed to register blos snapshotter")

		return
	}

	if sysupgradeMgr != nil {
		if err = reg.Register("sysupgrade", &sysupgrade.Snapshotter{Manager: sysupgradeMgr}); err != nil {
			log.Error().Err(err).Msg("instrumentation: failed to register sysupgrade snapshotter")

			return
		}
	}

	// A typed nil must never reach the Provider interface field, so the
	// section is registered only when the cache exists.
	if wifiProvider != nil {
		if err = reg.Register("wireless", &wireless.Snapshotter{Provider: wifiProvider}); err != nil {
			log.Error().Err(err).Msg("instrumentation: failed to register wireless snapshotter")

			return
		}
	}

	if hwManager != nil {
		if err = reg.Register("hardware", &hardware.Snapshotter{Manager: hwManager}); err != nil {
			log.Error().Err(err).Msg("instrumentation: failed to register hardware snapshotter")

			return
		}
	}

	if jamDetector != nil {
		if err = reg.Register("jamdetect", &jamdetect.Snapshotter{Detector: jamDetector}); err != nil {
			log.Error().Err(err).Msg("instrumentation: failed to register jamdetect snapshotter")

			return
		}
	}

	worker, err := instrumentation.NewWorker(instrumentation.WorkerOptions{
		Registry:       reg,
		Interval:       time.Duration(cfg.GetInstrumentationIntervalSecs()) * time.Second,
		OutputDir:      cfg.GetInstrumentationSnapshotDir(),
		FilenamePrefix: "openmanetd-snapshot",
		Log:            instrLog,
	})
	if err != nil {
		log.Error().Err(err).Msg("instrumentation: failed to construct snapshot worker")

		return
	}

	go worker.Run(ctx)
}

// newScannerManager builds the scanner manager, its P25 control-channel
// monitor (airspy_rx / rtl_sdr through internal/sdr) and the conventional
// analog scanner on the scan RTL-SDR, starts their goroutines on ctx (done
// closes when both exit), and starts the manager when
// scanner.enable is set. gps may be nil (GNSS disabled); it is passed as a
// nil interface, never a typed nil pointer. A node without the capture
// tools installed reports the control channel as unavailable.
func newScannerManager(ctx context.Context, cfg *config.Config, gps *gpsd.GPSService) (*scanner.Manager, <-chan struct{}) {
	mon := p25mon.New(p25mon.Options{Log: logger.GetLogger("p25mon")})
	conv := conventional.New(conventional.Options{Log: logger.GetLogger("conventional")})
	done := make(chan struct{})

	go func() {
		defer close(done)

		var wg sync.WaitGroup

		wg.Go(func() { conv.Run(ctx) })
		mon.Run(ctx)
		wg.Wait()
	}()

	opts := scanner.Options{
		Log:          logger.GetLogger("scanner"),
		UCI:          network.NewUCINetworkConfigReader(),
		Monitor:      mon,
		Conventional: conv,
	}
	if gps != nil {
		opts.Position = gps
	}

	sc := cfg.GetScanner()
	mgr := scanner.NewManager(opts, sc)

	if sc.Enable {
		mgr.Enable()
	}

	return mgr, done
}

// buildTerminalManager constructs the web-terminal manager when the feature
// is enabled in config, or returns nil when disabled. Returning nil signals
// to the frontend handler that the route should answer 404.
func buildTerminalManager(cfg *config.Config, log zerolog.Logger) *terminal.Manager {
	if !cfg.GetTerminalEnable() {
		return nil
	}

	if !cfg.GetAuthEnable() {
		log.Warn().Msg("terminal: web terminal root shell is enabled while UI auth is disabled; anyone who can reach the UI has root")
	}

	tcfg := terminal.DefaultConfig()
	tcfg.Shell = cfg.GetTerminalShell()

	return terminal.New(log.With().Str("subsystem", "terminal").Logger(), tcfg)
}

// applyRuntimeTuning configures Go runtime parameters and optionally starts
// the pprof debug endpoint based on the application configuration.
func applyRuntimeTuning(cfg *config.Config, log zerolog.Logger) {
	prof := board.CurrentExecutionProfile()

	cfgGOMAXPROCS := cfg.GetRuntimeGOMAXPROCS()
	if n := resolveGOMAXPROCS(cfgGOMAXPROCS, prof); n > 0 {
		runtime.GOMAXPROCS(n)

		source := "board"
		if cfgGOMAXPROCS > 0 {
			source = "config"
		}

		log.Info().Int("gomaxprocs", n).Str("source", source).Msg("Applied GOMAXPROCS")
	}

	if cfg.GetDebugPprof() {
		pprofAddr := cfg.GetDebugPprofAddress()

		go func() {
			log.Info().Str("addr", pprofAddr).Msg("pprof debug endpoint enabled")

			if err := http.ListenAndServe(pprofAddr, nil); err != nil { //nolint:gosec
				log.Error().Err(err).Msg("pprof server failed")
			}
		}()
	}
}

// resolveGOMAXPROCS returns the GOMAXPROCS value to apply, or 0 to leave Go's
// runtime default (runtime.NumCPU()) untouched. An explicit config value
// (> 0) takes precedence over the board's recommendation; otherwise the
// board's ExecutionProfile value is used (which may itself be 0 = no override).
func resolveGOMAXPROCS(cfgVal int, prof board.ExecutionProfile) int {
	if cfgVal > 0 {
		return cfgVal
	}

	return prof.GOMAXPROCS
}

// buildWifiProvider constructs the TTL-bounded wireless cache shared by
// the API handlers, the instrumentation snapshotter, and the netlink
// interface classifier (interfaceProvider.WifiInterfaces), or returns nil
// when alfred is disabled (manager is nil) or when mgmt.NewManager
// tolerated a failed nl80211 init (manager.WirelessConfig is nil, e.g.
// the family is absent or the driver isn't loaded). NewManager logs
// and continues in that case rather than failing startup, so wrapping
// a nil WirelessConfig here would hand the cache a nil *wifi.Client
// and panic on the first Refresh; returning nil instead leaves the API
// and the snapshot with no wifi provider, same as before this cache
// existed. Building the cache once here and handing the same pointer
// to both consumers means the snapshot adds no netlink polling of its
// own.
func buildWifiProvider(manager *mgmt.ManagementConfig) *handlers.CachedWirelessProvider {
	if manager == nil || manager.WirelessConfig == nil {
		return nil
	}

	return handlers.NewCachedWirelessProvider(manager.WirelessConfig, handlers.DefaultWirelessCacheTTL)
}

// startMeshNeighborsSnapshotter constructs and starts the
// MeshNeighborsSnapshotter when alfred is enabled and the manager has
// produced a client. Returns a typed-nil-safe interface value (the
// literal `nil`, not a typed nil pointer wrapped in an interface) so
// the APIServer nil-check on the field behaves correctly.
func startMeshNeighborsSnapshotter(
	ctx context.Context,
	cfg *config.Config,
	manager *mgmt.ManagementConfig,
) batmanadv.MeshNeighborsProvider {
	if manager == nil || !cfg.GetAlfredDataTypeMeshNeighbors() {
		return nil
	}

	alfredClient := manager.Client()
	if alfredClient == nil {
		return nil
	}

	snap := &batmanadv.MeshNeighborsSnapshotter{
		Log:      logger.GetLogger("mesh-neighbors"),
		Client:   alfredClient,
		Interval: batmanadv.DefaultMeshNeighborsSnapshotInterval,
	}
	snap.Start(ctx)

	return snap
}

func resetDBOnStart(ctx context.Context, db *models.Queries, log zerolog.Logger) error {
	log.Info().Msg("Resetting database on start as per configuration")
	// Add any additional tables that need to be cleared here
	err := db.DeleteAllMeshNodes(ctx)
	if err != nil {
		return err
	}

	return nil
}
