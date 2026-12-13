package server

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"t3go/internal/httpbody"
	"t3go/internal/web"
)

type Config struct {
	LogLevel                                                                 string
	LogWebSocketEvents                                                       bool
	policy                                                                   *policyDocument
	Desktop                                                                  *DesktopBootstrap
	Base, Cwd, Host, Mode, Version, UpstreamVersion, DevURL                  string
	Port, TailscalePort                                                      int
	TailscaleServe                                                           bool
	AutoPort, Browser, Bootstrap, PrivateNetworkOnly, ExplicitBase, Headless bool
}
type Server struct {
	log                 *slog.Logger
	usageLimitsWake     chan struct{}
	usageLimitSnapshots []object
	openCode            openCodeProcesses
	chrome              previewChrome
	mediaConnections    map[string]map[*mediaSession]bool
	previews            previewSessions
	editors             editorCache
	codexInstall        codexInstaller
	localOrigin         string
	browserOrigins      map[string]bool
	hooks               scheduledHooks
	activeSchedules     sync.Map // Task IDs reserved for dispatch.
	workflows           workflowCatalog
	commandTails        commandTails
	guestImages         guestReplyImages
	guestKey            cachedSigningSecret
	connector           atomic.Pointer[liveConnector]
	relayProbes         pullReadMemoryCache[relayProbeKey, relayVersion]
	discoveryEnv        discoveryEnv
	promptSuggestions   sync.Map
	retention           retentionState
	featureFlags
	appLogin          githubAppLogin
	mcpThreads        mcpThreadRegistry
	gatewayIcons      sync.Map
	gatewayLogins     sync.Map // OAuth state keyed by server name and resource URL.
	mcpEndpoint       string
	linkAnswers       sync.Map // Card ID to completion channel while an answer is in progress.
	peerMcpSessions   sync.Map // Outbound transport sessions, keyed by environment ID and origin.
	mcpUploadOwners   sync.Map // Pending upload ID to mcpUploadOwner.
	recoveringMoves   sync.Map // Threads whose peer may already have received the import.
	handoffThreads    sync.Map // One worktree handoff per calling thread.
	mcpExposure       mcpToolExposure
	mcpSessions       sync.Map            // Transport session IDs live until DELETE or restart.
	mcpCodes          map[string]mcpGrant // guarded by accessWrites
	mcpKey            []byte
	identityRefreshes map[string]*turnIdentityRefresh
	identities        projectIdentities
	clones            projectClones
	linkedRefreshes   linkedThreadRefreshes
	issueDetails      pullReadMemoryCache[string, object]
	guideRuns         reviewGuideRuns
	pullRevisions     pullRevisions
	pullReports       pullStateReports
	findCache         threadFindCache
	storage           storageMonitor
	statuses          statusRegistry
	statusFetch       gitFetchPool
	reviewCache       reviewCache
	github            githubClient
	forges            map[string]detectedForge
	branches          gitBranches
	rpcSequence       atomic.Uint64
	settlement        settlementWorker
	effectWake        chan struct{}
	taskWake          chan struct{}
	codexSession      codexSessionState
	acpInstructions   sync.Map // Thread ID to ACP prompt delivery state.
	terminals         *terminalManager
	approvals         map[string]*approval
	questions         sync.Map // Runtime request ID to a live provider callback.
	ctx               context.Context
	runs              map[string]*turn
	jobs              sync.WaitGroup
	closing           bool
	secrets           secretResolver
	requestSecrets    secretRequestState
	textModels        sync.Map
	manifest          modelManifestCache
	credits           sync.Map
	hubRefresh        chan struct{}
	chatBroker        chatTokenBroker
	chatControllers   sync.Map
	providers         providerRegistry
	maintenance       providerMaintenance
	Config
	*store
	dir, started, label string
	trace               traceLog
	traceRPC            bool
	mu                  sync.Mutex
	subs                map[*streamSubscription]struct{}
	connections         map[string]map[*socket]bool
	assets              assetState
	scratch             scratchProbe
	workspaceMoveMu     sync.Mutex
	projectMu           sync.Mutex
	launchLocks         [64]sync.Mutex
	queueLocks          [64]sync.Mutex
	gitActions          workspaceCaptureLocks
	captureLocks        workspaceCaptureLocks
	captureSlots        chan struct{}
	titleSlots          chan struct{}
	worktreeLeases      workspaceCaptureLocks
	setups              setupRegistry
	recreatedWorktrees  sync.Map // thread ID -> *restoredWorktree awaiting setup
	reservations        workspaceReservations
	checkpointStates    sync.Map // scope ID -> repositoryBaseline, protected by the workspace lock
	taskLeases          [64]sync.Mutex
	layoutLocks         [64]sync.Mutex
	folderSyncDue       map[string]time.Time
	themes              themeCatalog
	settleScriptMu      sync.Mutex
	settleScriptAt      map[string]string
	hostFiles           sync.RWMutex
	settingsMu          sync.Mutex
	keys                keyConfig
	configSubs          map[*configSubscription]bool
	accessSubs          map[*accessSubscription]bool
	accessWrites        sync.Mutex
	legacyLocks         [64]sync.Mutex
	exportSlots         chan struct{}
	browseStats         chan struct{}
}

type streamSubscription struct {
	commandKey commandKey
	identities []identityChange
	topic      string
	wake       chan struct{}
	refresh    bool // A notification without a log cursor requires a snapshot.
}

func (s *Server) notify(topic string) { s.signalStream(topic, true) }

func (s *Server) signalStream(topic string, refresh bool) {
	if topic == "shell" || strings.HasPrefix(topic, "thread/") {
		s.linkedRefreshes.notify()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if sub.topic != topic {
			continue
		}
		sub.refresh = sub.refresh || refresh
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Server) environmentLabel() string {
	raw, _ := s.readEffectiveSettings()
	if label := strings.Trim(rawString(raw, "environmentName"), jsWhitespace); label != "" && jsLength(label) <= 64 {
		return label
	}
	return s.label
}

func (s *Server) descriptor() object {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x64"
	case "arm64":
	default:
		arch = "other"
	}
	osName := runtime.GOOS
	if osName != "windows" && osName != "linux" && osName != "darwin" {
		osName = "unknown"
	}
	platform := object{"os": osName, "arch": arch}
	if kind := environmentMachine(); kind != "" {
		platform["machine"] = kind
	}
	return object{"environmentId": s.id, "label": s.environmentLabel(), "platform": platform, "serverVersion": s.UpstreamVersion, "databaseMigration": s.migrationHead, "orchestrationProtocolVersion": 2, "capabilities": object{"deviceHub": false, "standaloneIssueTrackers": false, "environmentName": true, "threadWorkspaceMoves": true, "repositoryIdentity": true, "connectionProbe": true, "accessTokenRenewal": true, "secretSourceCheck": true, "environmentThemes": true, "databaseStorage": true, "storageCleanup": true, "storageCleanupRun": true, "projectWorktreeCleanup": true, "settledWorktreeCleanup": true, "worktreesDirectory": true, "usageLimitSources": true, "usagePriceOverrides": true, "threadRestartContinuation": true, "usageModelAliases": true, "threadVisitedTracking": true, "threadSettlement": true, "scheduledTaskGateScripts": true, "threadGroups": true, "attachmentUploads": true, "questionAttachments": true, "fileAttachments": object{"maxUploadBytes": standardFileLimit}, "threadPinning": true, "threadPinReorder": true, "threadActiveReorder": true, "threadSnooze": true, "threadAutoSettleOptOut": true, "linkedThreadRefreshes": true, "mcpModeLimitHeader": true, "linkFence": true, "peerLinkPairingCodes": true, "linkClientPairing": true, "linkPairingForLink": true, "linkThreadStream": true, "shellThreadFamilies": true, "shellOlderSettled": true}}
}

//go:embed mobilelinks/*.json
var mobileLinks embed.FS

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	for _, name := range []string{"apple-app-site-association", "apple-app-site-association.json", "assetlinks.json"} {
		mux.HandleFunc("GET /.well-known/"+name, func(w http.ResponseWriter, r *http.Request) {
			file := strings.TrimSuffix(name, ".json") + ".json"
			w.Header().Set("Content-Type", "application/json")
			http.ServeFileFS(w, r, mobileLinks, "mobilelinks/"+file)
		})
	}
	for _, method := range []string{"GET", "POST", "PUT", "PATCH"} {
		mux.HandleFunc(method+" /api/hooks/{hookId}/{token}", s.receiveWebhook)
	}
	mux.HandleFunc("GET /.well-known/t3/desktop-readiness", func(w http.ResponseWriter, r *http.Request) {
		challenge := r.URL.Query().Get("challenge")
		if s.Desktop == nil || s.Desktop.DesktopReadinessSecret == nil || challenge == "" || jsLength(challenge) > 128 {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, desktopMAC(*s.Desktop.DesktopReadinessSecret, "t3-desktop-readiness:"+challenge))
	})
	mux.HandleFunc("GET /.well-known/t3/environment", func(w http.ResponseWriter, r *http.Request) { response(w, 200, s.descriptor()) })
	for _, path := range []string{"/api/guest/item", "/api/guest/media", "/api/guest/command-output", "/api/guest/render", "/api/guest/history", "/api/guest/attachment"} {
		mux.HandleFunc("GET "+path, s.guestRead)
	}
	mux.HandleFunc("POST /api/guest/redeem", s.guestRedeem)
	mux.HandleFunc("POST /api/guest/messages", s.guestSubmit)
	mux.HandleFunc("GET /api/guest/stream", s.guestStream)
	mux.HandleFunc("GET /api/guest/session", s.guestSession)
	mux.HandleFunc("GET /api/auth/session", s.session)
	mux.HandleFunc("POST /api/auth/connect-devices/approve", s.deviceAccess)
	mux.HandleFunc("POST /api/auth/connect-devices/revoke", s.deviceAccess)
	mux.HandleFunc("POST /api/auth/browser-session", s.login)
	mux.HandleFunc("POST /oauth/token", s.exchangeAccessToken)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", mcpMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", mcpMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", mcpMetadata)
	mux.HandleFunc("POST /oauth/mcp/register", s.mcpRegister)
	mux.HandleFunc("GET /oauth/mcp/authorize", s.mcpAuthorize)
	mux.HandleFunc("POST /oauth/mcp/approval", s.mcpApproval)
	mux.HandleFunc("POST /oauth/mcp/decision", s.mcpDecision)
	mux.HandleFunc("POST /oauth/mcp/token", s.mcpExchange)
	mux.HandleFunc("POST /oauth/mcp/revoke", s.mcpRevoke)
	mux.HandleFunc("POST "+peerClientPairingPath, s.issuePeerPairing)
	for _, route := range []string{"stream", "history", "item"} {
		mux.HandleFunc("GET "+peerThreadPath+route, s.peerThreadHTTP)
	}
	for _, pattern := range []string{"POST /api/auth/pairing-token", "POST /api/auth/pairing-links/revoke", "POST /api/auth/clients/revoke", "POST /api/auth/clients/revoke-others"} {
		mux.HandleFunc(pattern, s.access)
	}
	mux.HandleFunc("POST /api/auth/websocket-ticket", s.ticket)
	mux.HandleFunc("POST /api/auth/websocket-ticket/{use}", s.ticket)
	mux.HandleFunc("POST /api/observability/v1/traces", s.traces)
	mux.HandleFunc("POST /api/pull-requests/diff", s.pullDiffHTTP)
	mux.HandleFunc("GET /api/projects", s.projectHTTP)
	mux.HandleFunc("POST /api/projects/mutate", s.projectHTTP)
	mux.HandleFunc("GET /api/orchestration/shell", func(w http.ResponseWriter, r *http.Request) {
		if !s.requireOrchestrationRead(w, r) {
			return
		}
		query := r.URL.Query()
		if query.Has("resumeFrom") {
			if after, ok := jsNumber(query.Get("resumeFrom")); ok && safeInteger(after) && after >= 0 {
				ok, e := s.httpShellResumable(r.Context(), int64(after))
				if e != nil {
					http.Error(w, "shell snapshot failed", 500)
					return
				}
				if ok {
					response(w, 200, object{"resumable": true})
					return
				}
			}
		}
		v, e := s.shellSnapshot(false, shellTrim{idle: query.Get("omitIdleSubagents") == "1", older: query.Get("omitOlderSettled") == "1"})
		if e != nil {
			http.Error(w, "shell snapshot failed", 500)
			return
		}
		v["projectIdentities"] = projectIdentitiesDigest(v["projects"].([]object))
		wire := shellWireOptions{query.Get("compactShell") == "1", query.Get("compactIds") == "1"}
		response(w, 200, wire.encode(v, false))
	})
	mux.HandleFunc("GET /api/orchestration/threads/{thread}", s.threadHTTP)
	mux.HandleFunc("GET /api/orchestration/threads/{thread}/{view}", s.threadHTTP)
	mux.HandleFunc("GET /ws", s.socket)
	mux.HandleFunc("GET /api/preview-stream/", s.previewStream)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.DevURL != "" && loopback((&url.URL{Host: r.Host}).Hostname()) {
			http.Redirect(w, r, strings.TrimRight(s.DevURL, "/")+r.URL.RequestURI(), 302)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			web.Serve(w, r, s.id)
			return
		}
		http.NotFound(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.EscapedPath(), "/mcp/up/") {
			s.gatewayHTTP(w, r)
			return
		}
		if r.URL.EscapedPath() == "/mcp" {
			s.mcpHTTP(w, r)
			return
		}
		if s.browserCORS(w, r) {
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.EscapedPath(), uploadPrefix) {
			s.serveUpload(w, r)
			return
		}
		if strings.HasPrefix(r.URL.EscapedPath(), "/api/assets/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			s.serveAsset(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Run()
}
func (c *Config) listen() (net.Listener, error) {
	for {
		ln, err := net.Listen("tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
		if err == nil || !c.AutoPort || c.Port >= 65535 || !strings.Contains(err.Error(), "address already in use") {
			return ln, err
		}
		c.Port++
	}
}

func Serve(ctx context.Context, c Config) error {
	logger, err := serverLogger(c.LogLevel)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	channel, err := serviceLauncherChannel(c.Version)
	if err != nil {
		return err
	}
	if channel != nil {
		defer channel.Close()
	}
	desktop := c.Mode == "desktop" && c.Desktop != nil
	supervised := channel != nil || desktop
	watchLauncher(ctx, channel, cancel, desktop, os.Getppid())
	bind := c
	if err := bind.checkClientPolicy(); err != nil {
		return err
	}
	if err := bind.checkPolicyPort(ctx); err != nil {
		return err
	}
	traceBytes, err := traceConfigInt("T3CODE_TRACE_MAX_BYTES", 10<<20)
	if err != nil {
		return err
	}
	traceFiles, err := traceConfigInt("T3CODE_TRACE_MAX_FILES", 10)
	if err != nil {
		return err
	}
	dir := filepath.Join(c.Base, "userdata")
	if c.DevURL != "" && !c.ExplicitBase {
		dir = filepath.Join(c.Base, "dev")
	}
	db, e := openStore(dir)
	if e != nil {
		return e
	}
	defer runRequestedReclaim(dir)
	defer db.close()
	db.exportReaders, e = openTranscriptReaders(filepath.Join(dir, "statev2.sqlite"))
	if e != nil {
		return e
	}
	s := &Server{browserOrigins: trustedBrowserOrigins(c.DevURL), hubRefresh: make(chan struct{}, 1), secrets: secretResolver{access: make(chan struct{}, 1)}, providers: providerRegistry{refresh: make(chan struct{}, 1), changed: make(chan struct{}, 1)}, featureFlags: readFeatureFlags(), clones: projectClones{actions: make(chan struct{}, 1)}, settlement: settlementWorker{full: make(chan struct{}, 1), targeted: make(chan struct{}, 1), pending: map[string]bool{}, running: map[string]bool{}}, effectWake: make(chan struct{}, 1), captureSlots: make(chan struct{}, 4), titleSlots: make(chan struct{}, 4), terminals: newTerminalManager(dir, c.Version), browseStats: make(chan struct{}, 2), exportSlots: make(chan struct{}, 2), ctx: ctx, runs: map[string]*turn{}, approvals: map[string]*approval{}, Config: c, store: db, dir: dir, started: now(), label: hostLabel(c.Cwd), subs: make(map[*streamSubscription]struct{})}
	s.log = logger
	s.manifest.load(dir)
	s.taskWake = make(chan struct{}, 1)
	s.usageLimitsWake = make(chan struct{}, 1)
	s.linkedRefreshes.wake = make(chan struct{}, 1)
	s.linkedRefreshes.changed = make(chan struct{})
	if e = os.MkdirAll(s.terminals.dir, 0700); e != nil {
		return e
	}
	tracePath := os.Getenv("T3CODE_TRACE_FILE")
	if tracePath == "" {
		tracePath = filepath.Join(dir, "logs", "server.trace.ndjson")
	}
	s.traceRPC = true
	if value := os.Getenv("T3CODE_TRACE_TIMING_ENABLED"); value != "" {
		s.traceRPC, e = strconv.ParseBool(value)
		if e != nil {
			return e
		}
	}
	for _, setting := range []struct {
		name  string
		value int
	}{{"maxBytes", traceBytes}, {"maxFiles", traceFiles}} {
		if setting.value < 1 {
			fmt.Printf("[%s] ERROR (#2): RotatingFileSinkConfigurationError: %s must be >= 1 (received %d)\n", time.Now().Format("15:04:05.000"), setting.name, setting.value)
			return ErrCLIReported
		}
	}
	s.trace = traceLog{path: tracePath, maxBytes: int64(traceBytes), files: traceFiles}
	if e = s.reconcileLegacyThreads(); e != nil {
		return fmt.Errorf("import legacy threads: %w", e)
	}
	if e = s.recoverScheduledTasks(ctx); e != nil {
		fmt.Fprintln(os.Stderr, "recover interrupted scheduled tasks:", e)
	}
	if e = s.initKeys(); e != nil {
		return e
	}
	if e = s.initProjectSettings(); e != nil {
		return fmt.Errorf("initialize project settings: %w", e)
	}
	ln, e := bind.listen()
	if e != nil {
		return e
	}
	defer ln.Close()
	if e = s.revokePolicyClients(ctx); e != nil {
		return e
	}
	if _, err := loadCloudKeyPair(filepath.Join(s.dir, "secrets")); err != nil {
		return err
	}
	s.mcpKey, e = loadSigningSecret(filepath.Join(s.dir, "secrets", "mcp-oauth-signing-key.bin"))
	if e != nil {
		return e
	}
	s.clearDisabledCloudLink()
	address := ln.Addr().(*net.TCPAddr)
	s.Port = address.Port
	mcpHost := address.IP.String()
	if address.IP.IsUnspecified() {
		mcpHost = "127.0.0.1"
	}
	s.mcpEndpoint = "http://" + net.JoinHostPort(mcpHost, strconv.Itoa(s.Port)) + "/mcp"
	defer s.mcpThreads.close()
	display := c.Host
	if net.ParseIP(display).IsUnspecified() {
		display = "127.0.0.1"
	}
	if c.Host == "::" {
		display = "::1"
	}
	origin := "http://" + net.JoinHostPort(display, strconv.Itoa(s.Port))
	s.localOrigin = origin
	defer func() {
		s.recordUpdateContinuations()
		if err := s.recoverRuntimeQueues(context.WithoutCancel(ctx), "shutdown"); err != nil {
			fmt.Fprintln(os.Stderr, "recover runtime queues:", err)
		}
	}()
	if e = s.recoverRuntimeQueues(ctx, "startup"); e != nil {
		return fmt.Errorf("ServerRuntimeStartupError: Server runtime startup failed before command readiness. %w", e)
	}
	s.seedProviderSnapshots()
	s.jobs.Add(1)
	go s.watchProviders(ctx)
	s.jobs.Go(s.watchUsageLimits)
	defer func() {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		cancel()
		s.terminals.shutdown()
		s.jobs.Wait()
	}()
	if err := s.recoverUnreadSteers(); err != nil {
		fmt.Fprintln(os.Stderr, "inspect unread steering messages:", err)
	}
	if e = s.startLinkedThreadRefreshes(); e != nil {
		return e
	}
	s.startIdentityWorkers()
	s.startStorage(cancel, supervised)
	s.startStorageRetention()
	s.jobs.Go(s.watchKeepAwake)
	s.jobs.Go(s.resumeAfterUpdate)
	s.startWorkflowCatalog()
	s.watchSettings()
	s.watchThemes()
	h := s.routes()
	if c.Bootstrap {
		var exists bool
		if e = db.db.QueryRow("SELECT EXISTS(SELECT 1 FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL)", c.Cwd).Scan(&exists); e != nil {
			return e
		}
		if !exists {
			_, e = s.mutate(object{"type": "project.create", "commandId": uuid.NewString(), "projectId": uuid.NewString(), "title": filepath.Base(c.Cwd), "workspaceRoot": c.Cwd})
			if e != nil {
				return e
			}
		}
	}
	s.pullReports.wake = make(chan struct{}, 1)
	s.jobs.Go(s.pollScheduledTasks)
	s.jobs.Go(s.syncReportedPulls)
	s.jobs.Go(s.prunePullCache)
	s.jobs.Go(s.clearDetachedBranchPulls)
	s.startConfirmedConnector(mcpHost)
	s.jobs.Go(s.autoPullProjectsAtStartup)
	s.jobs.Go(s.importLegacyTranscripts)
	s.jobs.Go(s.recoverPeerHandoffs)
	s.jobs.Go(s.drainLocalEffects)
	s.jobs.Go(s.deliverTaskWakes)
	s.startSettlement()
	link, announcement, e := s.startupAccess(origin, channel != nil)
	if e != nil {
		return e
	}
	runtimePath := filepath.Join(dir, "server-runtime.json")
	state := object{"version": 1, "pid": os.Getpid(), "host": c.Host, "port": s.Port, "origin": origin, "startedAt": s.started, "serverVersion": s.Version, "managedPolicy": c.policy.loaded(), "ownerId": uuid.NewString()}
	if channel != nil {
		state["serviceManaged"] = true
	}
	if c.PrivateNetworkOnly {
		state["privateNetworkOnly"] = true
		ln = &lanListener{Listener: ln}
	}
	if c.DevURL != "" {
		state["devUrl"] = c.DevURL
	}
	if e = atomicFile(runtimePath, []byte(jsonValue(state))); e != nil {
		return e
	}
	defer os.Remove(runtimePath)
	httpd := &http.Server{Handler: httpbody.Compress(h), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- httpd.Serve(ln) }()
	s.log.Info("server listening", "address", address.String(), "version", c.Version, "trace_file", tracePath)
	if c.TailscaleServe {
		stopRoute := s.startServeRoute(ctx, ln.Addr().(*net.TCPAddr))
		defer stopRoute()
	}
	if announcement != "" {
		fmt.Println(announcement)
	}
	if c.Browser && (c.Mode == "web" || c.DevURL != "") {
		go func() {
			if err := openBrowser(link); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()
	}
	select {
	case <-ctx.Done():
		s.log.Info("server stopping")
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpd.Shutdown(shutdown)
	case e = <-done:
		if errors.Is(e, http.ErrServerClosed) {
			return nil
		}
		return e
	}
}
