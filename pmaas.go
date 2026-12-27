package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/avanha/pmaas-core/config"
	"github.com/avanha/pmaas-core/internal/clock"
	"github.com/avanha/pmaas-core/internal/configstore"
	"github.com/avanha/pmaas-core/internal/dispatcher"
	"github.com/avanha/pmaas-core/internal/entitymanager"
	"github.com/avanha/pmaas-core/internal/eventmanager"
	pmaashttp "github.com/avanha/pmaas-core/internal/http"
	corelogging "github.com/avanha/pmaas-core/internal/logging"
	"github.com/avanha/pmaas-core/internal/plugins"
	"github.com/avanha/pmaas-core/internal/pmaasserver"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/entity"
	"github.com/avanha/pmaas-spi/events"
)

const PmaasServerPmaasEntityId = "PMAAS_SERVER"

type PMAAS struct {
	log         *slog.Logger
	logRegistry *corelogging.Registry
	config      *config.Config
	// serverZone is the server's time zone, nil if it has no name (see resolveZone).
	serverZone            *time.Location
	plugins               []*plugins.PluginWrapper
	entityManager         *entitymanager.EntityManager
	eventManager          *eventmanager.EventManager
	dispatcher            *dispatcher.Dispatcher
	selfType              reflect.Type
	pmaasServerAdapter    pmaasserver.PmaasServer
	closedCallbackChannel chan func()
	configStore           *configstore.ConfigStore

	// menuEntries/menuEntriesByShortName hold the navigation menu built from every plugin's
	// menu-visible routes (see registerMenuRoute). Both are populated only while plugins are
	// being initialized (Init runs synchronously, plugin by plugin, before the HTTP server ever
	// starts accepting requests) and are never modified afterward, so getMenu can be called from
	// any goroutine without locking.
	menuEntries            []*spi.MenuEntry
	menuEntriesByShortName map[string]*spi.MenuEntry

	// entityInfo is what the server knows of each entity beyond what the entity manager keeps: its name, the plugin that owns it, and
	// how it looks on a page (see GetEntityViews). Registrations come from the plugins' goroutines and reads from page handlers.
	entityInfoMu sync.RWMutex
	entityInfo   map[string]*entityInfo

	// tlsCertificateProvider is set by at most one plugin's ProvideTLSCertificate call, during Init
	// or Start - i.e. before startHttpServer ever reads it, since that only happens after every
	// plugin has finished starting (see internalRun). Like menuEntries, it's only ever written while
	// plugins are being initialized/started sequentially, so no locking is needed here.
	tlsCertificateProvider func(*tls.ClientHelloInfo) (*tls.Certificate, error)

	// historyProviderDeclared is set when a plugin declares itself a history provider, during Init, which completes for
	// every plugin before any is started. It is atomic because plugins read it from their own goroutines.
	historyProviderDeclared atomic.Bool

	// rootStatusHandler is set by at most one plugin's ProvideRootStatusHandler call, during
	// Init or Start, under the same timing/locking reasoning as tlsCertificateProvider above.
	rootStatusHandler spi.RootStatusHandlerFunc

	// startTime/pluginVersions/assemblyName/assemblyVersion/assemblyCommitTime back
	// getServerStatus's ServerStatus.Uptime/Plugins/AssemblyName/AssemblyVersion/CommitTime.
	// startTime is set once, in NewPMAAS, and the rest are resolved once, right after
	// instance.plugins is populated - none of them ever change afterward, so getServerStatus
	// can read them from any goroutine without locking.
	startTime          time.Time
	pluginVersions     []spi.PluginVersion
	assemblyName       string
	assemblyVersion    string
	assemblyCommitTime time.Time
}

func NewPMAAS(config *config.Config) *PMAAS {
	// The loggers come first, and are at their defaults until the levels that were kept are read, which needs the config
	// store, which logs.
	var configStore *configstore.ConfigStore

	logRegistry := corelogging.NewRegistry(os.Stdout, func(settings corelogging.Settings) error {
		return configStore.Save(reflect.TypeOf(settings), settings)
	})
	configStore = configstore.NewConfigStore(logRegistry.Logger("core.configstore"))
	restoreLogLevels(logRegistry, configStore)

	instance := &PMAAS{
		config:        config,
		log:           logRegistry.Logger("core"),
		logRegistry:   logRegistry,
		entityManager: entitymanager.NewEntityManager(logRegistry.Logger("core.entitymanager")),
		eventManager:  eventmanager.NewEventManager(logRegistry.Logger("core.eventmanager")),
		dispatcher:    dispatcher.NewDispatcher(logRegistry.Logger("core.dispatcher")),
		configStore:   configStore,
		startTime:     time.Now(),
	}
	instance.selfType = reflect.ValueOf(instance).Elem().Type()
	instance.resolveZone(machineZoneEnvironment())
	instance.pmaasServerAdapter = pmaasServerAdapter{pmaas: instance}
	instance.plugins = createPluginWrappers(logRegistry.Logger("core.plugins"), instance.pmaasServerAdapter, withClock(config))
	instance.pluginVersions = collectPluginVersions(instance.plugins)
	buildInfo, _ := debug.ReadBuildInfo()
	instance.assemblyName, instance.assemblyVersion = assemblyInfo(buildInfo)
	instance.assemblyCommitTime = commitTime(buildInfo)

	// Create a channel and close it right away.  Plugins can use this to avoid the repetition and overhead of
	// creating and closing a channel.
	instance.closedCallbackChannel = make(chan func())
	close(instance.closedCallbackChannel)
	instance.menuEntriesByShortName = make(map[string]*spi.MenuEntry)
	instance.entityInfo = make(map[string]*entityInfo)

	return instance
}

// registerMenuRoute records fullPath's navigation-menu visibility for pluginShortName, applying
// HttpHandlerOptions' defaults: a plugin's list route (relativePath "") defaults to included, every
// other route defaults to excluded - either can be overridden via options.IncludeInMenu. Only one
// level of nesting is supported: every included non-list-route becomes a flat child of its plugin's
// single menu entry, regardless of how many path segments its relativePath has. Called only while
// plugins are being initialized (see containerAdapter.AddRouteWithOptions), before the HTTP server
// starts, so no synchronization is needed here or in getMenu.
func (pmaas *PMAAS) registerMenuRoute(
	pluginShortName string, fullPath string, relativePath string, options *spi.HttpHandlerOptions, priorityOverride *int) {
	isListRoute := relativePath == ""

	include := isListRoute
	if options.IncludeInMenu != nil {
		include = *options.IncludeInMenu
	}

	if !include {
		return
	}

	label := options.MenuLabel
	if label == "" {
		if isListRoute {
			label = pluginShortName
		} else {
			label = relativePath
		}
	}

	entry := pmaas.menuEntriesByShortName[pluginShortName]

	if entry == nil {
		entry = &spi.MenuEntry{}
		pmaas.menuEntriesByShortName[pluginShortName] = entry
		pmaas.menuEntries = append(pmaas.menuEntries, entry)
	}

	if isListRoute {
		entry.Path = fullPath
		entry.Label = label
		entry.Icon = options.MenuIcon
		entry.Priority = options.MenuPriority

		if priorityOverride != nil {
			entry.Priority = *priorityOverride
		}
	} else {
		entry.Children = append(entry.Children, spi.MenuEntry{Path: fullPath, Label: label, Icon: options.MenuIcon})
	}
}

// statusMenuPriority is where the Status entry goes unless the plugin that provides it is configured otherwise: first.
const statusMenuPriority = 100

// getMenu returns a snapshot of the navigation menu, in order: by priority, highest first, then by label without regard to case.
// The entries with a priority above 0 come first, and if there are any others a separator is put between the two. Each top-level
// entry is copied out of the pmaas.menuEntries pointers so the caller can't mutate this PMAAS instance's own state through it.
func (pmaas *PMAAS) getMenu() []spi.MenuEntry {
	result := make([]spi.MenuEntry, len(pmaas.menuEntries))

	for i, entry := range pmaas.menuEntries {
		result[i] = *entry
	}

	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Priority != result[j].Priority {
			return result[i].Priority > result[j].Priority
		}

		return strings.ToLower(result[i].Label) < strings.ToLower(result[j].Label)
	})

	// The first entry that is not set apart, if there is one after an entry that is.
	for i, entry := range result {
		if entry.Priority > 0 {
			continue
		}

		if i > 0 {
			result = slices.Insert(result, i, spi.MenuEntry{Separator: true})
		}

		break
	}

	return result
}

// withClock is the configured plugins with the server's own clock in front of them. It has to be there, and be
// started, before anything the assembly configured can ask for its events.
func withClock(conf *config.Config) []config.PluginWithConfig {
	return append(
		[]config.PluginWithConfig{config.NewPluginWithConfig(clock.NewPlugin(), config.PluginConfig{})},
		conf.Plugins()...)
}

func createPluginWrappers(log *slog.Logger, pmaasServerAdapter pmaasserver.PmaasServer, configuredPlugins []config.PluginWithConfig) []*plugins.PluginWrapper {
	wrappers := make([]*plugins.PluginWrapper, len(configuredPlugins))

	for i, plugin := range configuredPlugins {
		wrappers[i] = plugins.NewPluginWrapper(log, pmaasServerAdapter, plugin)
	}

	return wrappers
}

func (pmaas *PMAAS) Run() error {
	pmaas.log.Info("start")

	mainCtx, cancelFn := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancelFn()

	dispatcherCtx, dispatcherCancelFn := context.WithCancel(context.Background())

	errCh := make(chan error)

	go func() {
		err := pmaas.internalRun(mainCtx)
		dispatcherCancelFn()
		errCh <- err
	}()

	pmaas.dispatcher.Run(dispatcherCtx)

	return <-errCh
}

func (pmaas *PMAAS) internalRun(ctx context.Context) error {
	defer func() {
		for i := len(pmaas.plugins) - 1; i >= 0; i-- {
			pmaas.plugins[i].StopPluginRunner()
		}
	}()

	pmaas.log.Info("initializing")

	// Start and initialize each plugin
	for _, plugin := range pmaas.plugins {
		// Start the plugin's plugin runner goroutine and call Init on the plugin
		plugin.StartPluginRunner()

		// Create a container adapter
		ca := &containerAdapter{
			pmaas:  pmaas,
			target: plugin}

		// Synchronously execute the plugin's Init function via the plugin's plugin runner
		// goroutine, passing the container adapter.
		err := plugin.ExecVoidFn(func() { plugin.Instance.Init(ca) })

		if err != nil {
			panic(errors.New(fmt.Sprintf("%T Init failed: %s\n", ca.target.Instance, err)))
		}
	}

	pmaas.log.Info("starting core services")
	var err error

	err = pmaas.eventManager.Start()
	if err != nil {
		return err
	}

	err = pmaas.entityManager.Start()
	if err != nil {
		return err
	}

	pmaas.log.Info("starting plugins")

	startFailures := 0

	// Start plugins
	for _, plugin := range pmaas.plugins {
		err := plugin.ExecVoidFn(func() { plugin.Instance.Start() })

		if err == nil {
			plugin.Running = true
		} else {
			startFailures = startFailures + 1
			pmaas.log.Error("plugin failed to start", "plugin", plugin.ShortName(), "error", err)
		}
	}

	var httpServer *pmaashttp.HttpServer = nil

	if startFailures == 0 {
		httpServer, err = pmaas.startHttpServer()
		if err == nil {
			// Wait for the done signal
			pmaas.log.Info("running, waiting for done signal")
			<-ctx.Done()
		} else {
			pmaas.log.Error("HttpServer start failed", "error", err)
		}
	}

	if httpServer != nil {
		pmaas.stopHttpServer(httpServer)
	}

	pmaas.log.Info("stopping plugins")
	pmaas.stopPlugins(pmaas.plugins)

	pmaas.log.Info("stopping core services")

	// No timeouts here, unlike the HTTP server above. The HTTP server waits on clients we don't control;
	// these are our own code, so if either never returns, that's a bug to find, not to wait out.
	done := watchShutdownStep("the entity manager")
	pmaas.entityManager.Stop()
	done()

	done = watchShutdownStep("the event manager")
	pmaas.eventManager.Stop()
	done()

	pmaas.log.Info("end")

	return err
}

// baseUrls returns the base URLs the server may be addressed as: the configured ones, or, if none were
// configured, the single localhost address the server actually listens on (see defaultBaseUrl).
//
// The default is worked out here, when it's wanted, rather than when the config is created, because it
// depends on two things that aren't settled until the server starts: the final HttpPort, which an
// assembly may change after creating its config, and whether a plugin has provided a TLS certificate,
// which happens during plugin Init or Start. Only one scheme can be served on a port, and the
// certificate provider is exactly what decides which (see startHttpServer), so there's no need to
// list both.
func (pmaas *PMAAS) baseUrls() []string {
	if len(pmaas.config.BaseURLs) > 0 {
		return pmaas.config.BaseURLs
	}

	return []string{defaultBaseUrl(pmaas.config.HttpPort, pmaas.tlsCertificateProvider != nil)}
}

// defaultBaseUrl is the localhost base URL for a server listening on port, serving TLS or not. The port
// is left out when it's the scheme's default one, since that's how a client writes the Host header
// that getBaseUrl matches against.
func defaultBaseUrl(port int, serverUsesTls bool) string {
	scheme, schemeDefaultPort := "http", 80

	if serverUsesTls {
		scheme, schemeDefaultPort = "https", 443
	}

	if port == schemeDefaultPort {
		return scheme + "://localhost"
	}

	return fmt.Sprintf("%s://localhost:%d", scheme, port)
}

// getBaseUrl picks the base URL matching the given request's Host header. The scheme and host are
// always taken from configuration, never from the request itself: a request only selects which
// pre-configured base URL applies, it never supplies the value directly.
func (pmaas *PMAAS) getBaseUrl(r *http.Request) (string, error) {
	baseUrls := pmaas.baseUrls()

	for _, baseUrl := range baseUrls {
		parsed, err := url.Parse(baseUrl)

		if err != nil {
			pmaas.log.Warn("ignoring invalid configured base URL", "baseUrl", baseUrl, "error", err)
			continue
		}

		if parsed.Host == r.Host {
			return baseUrl, nil
		}
	}

	// Nothing in the response explains this to whoever clicked, so say what's wrong here, and what to do
	// about it: this is a configuration mistake that's easy to make (e.g. changing the HTTP port without
	// updating the base URLs).
	pmaas.log.Warn(describeBaseUrlMismatch(r, baseUrls))

	return "", fmt.Errorf("no configured base URL matches request host %q", r.Host)
}

// describeBaseUrlMismatch explains why no configured base URL matched r, and what to add to the
// configuration to make it match. The suggested URL's scheme is a guess from how this connection
// arrived, so it's wrong behind a proxy that terminates TLS; the host is exactly what the client used.
// Everything that came from the request is quoted, so a hostile Host header can't forge log lines.
func describeBaseUrlMismatch(r *http.Request, configured []string) string {
	scheme := "http"

	if r.TLS != nil {
		scheme = "https"
	}

	return fmt.Sprintf(
		"no configured base URL matches the request's host %q (%s %q, received over %s). "+
			"Configured base URLs: %q. If the server is meant to be reached at this address, add %q to "+
			"config.Config.BaseURLs (the scheme is guessed from this connection).",
		r.Host, r.Method, r.URL.Path, scheme, configured, scheme+"://"+r.Host)
}

func (pmaas *PMAAS) startHttpServer() (*pmaashttp.HttpServer, error) {
	httpServer := pmaashttp.NewHttpServer(pmaas.logRegistry.Logger("core.http"), pmaas.config.HttpPort)
	httpServer.RegisterPluginHandlers(pmaas.plugins)

	for pattern, handler := range pmaas.entityRoutes() {
		httpServer.Handle(pattern, handler)
	}

	if pmaas.tlsCertificateProvider != nil {
		httpServer.SetTLSCertificateProvider(pmaas.tlsCertificateProvider)
	}

	// Say what base URLs are in effect: they decide which requests can start an OAuth flow, and when they
	// were defaulted they're otherwise invisible.
	origin := "configured"

	if len(pmaas.config.BaseURLs) == 0 {
		origin = "defaulted from the HTTP port and whether a TLS certificate was provided; set Config.BaseURLs to override"
	}

	pmaas.log.Info("serving HTTP", "port", pmaas.config.HttpPort, "tls", pmaas.tlsCertificateProvider != nil,
		"baseUrls", pmaas.baseUrls(), "baseUrlsOrigin", origin)

	if pmaas.rootStatusHandler != nil {
		httpServer.SetRootHandler(pmaas.handleRootStatusRequest)
	}

	return httpServer, httpServer.Start()
}

// handleRootStatusRequest is only ever wired in as the server's root handler when
// rootStatusHandler is non-nil (see startHttpServer), so it never needs to check that itself.
func (pmaas *PMAAS) handleRootStatusRequest(w http.ResponseWriter, r *http.Request) {
	pmaas.rootStatusHandler(w, r, pmaas.getServerStatus())
}

// getServerStatus computes a fresh ServerStatus snapshot for the root status page - see
// IPMAASContainer.ProvideRootStatusHandler. Safe to call from any goroutine: pluginVersions and
// startTime never change after NewPMAAS, and readLoadAverage/readMemoryStats each read live
// process/system state independently, with no shared state of their own to guard.
func (pmaas *PMAAS) getServerStatus() spi.ServerStatus {
	return spi.ServerStatus{
		Uptime:          time.Since(pmaas.startTime),
		AssemblyName:    pmaas.assemblyName,
		AssemblyVersion: pmaas.assemblyVersion,
		CommitTime:      pmaas.assemblyCommitTime,
		Plugins:         pmaas.pluginVersions,
		LoadAverage:     readLoadAverage(),
		Memory:          readMemoryStats(),
	}
}

func (pmaas *PMAAS) stopHttpServer(httpServer *pmaashttp.HttpServer) {
	ctx, cancelFn := context.WithDeadline(context.Background(), time.Now().Add(10*time.Second))
	defer cancelFn()
	err := httpServer.Stop(ctx)

	if err != nil {
		pmaas.log.Error("error stopping HttpServer", "error", err)
	}
}

func (pmaas *PMAAS) stopPlugins(plugins []*plugins.PluginWrapper) {
	for i := len(plugins) - 1; i >= 0; i-- {
		plugin := plugins[i]
		startTime := time.Now()
		if plugin.Running {
			done := watchShutdownStep(fmt.Sprintf("plugin %T", plugin.Instance))
			pmaas.stopPlugin(plugin)
			done()
		}

		stopped := watchShutdownStep(fmt.Sprintf("the runner of plugin %T", plugin.Instance))
		plugin.StopPluginRunner()
		stopped()
		stopDuration := time.Now().Sub(startTime)
		pmaas.log.Info("stopped plugin", "plugin", plugin.ShortName(), "took", stopDuration)
	}
}

func (pmaas *PMAAS) stopPlugin(plugin *plugins.PluginWrapper) {
	var callbackChannel chan func() = nil
	err := plugin.ExecVoidFn(func() { callbackChannel = plugin.Instance.Stop() })

	if err != nil {
		pmaas.log.Error("plugin stop failed", "plugin", plugin.ShortName(), "error", err)
		plugin.Running = false
		return
	}

	doCallbacks := true

	for callback := range callbackChannel {
		if doCallbacks {
			err = plugin.ExecVoidFn(callback)

			if err != nil {
				pmaas.log.Error("plugin stop callback failed", "plugin", plugin.ShortName(), "error", err)
				doCallbacks = false
			}
		}
	}

	plugin.Running = false
}

func (pmaas *PMAAS) renderList(_ *plugins.PluginWrapper, w http.ResponseWriter, r *http.Request,
	options spi.RenderListOptions, items []interface{}) {
	alt := r.URL.Query()["alt"]

	if len(alt) > 0 && alt[0] == "json" {
		pmaas.renderJsonList(w, r, items)
		return
	}

	var renderPlugin spi.IPMAASRenderPlugin = nil
	for _, plugin := range pmaas.plugins {
		candidate, ok := plugin.Instance.(spi.IPMAASRenderPlugin)

		if ok {
			renderPlugin = candidate
			break
		}
	}

	if renderPlugin == nil {
		panic("No render plugin available")
	}

	renderPlugin.RenderList(w, r, options, items)
}

func (pmaas *PMAAS) renderJsonList(w http.ResponseWriter, _ *http.Request, items []interface{}) {
	b, err := json.MarshalIndent(items, "", "  ")

	if err == nil {
		_, err := w.Write(b)

		if err != nil {
			pmaas.log.Warn("error writing response", "error", err)
		}
	}
}

func (pmaas *PMAAS) getTemplate(
	sourcePlugin *plugins.PluginWrapper, templateInfo *spi.TemplateInfo) (compiledTemplate spi.CompiledTemplate, err error) {
	var templateEnginePlugin spi.IPMAASTemplateEnginePlugin = nil

	for _, plugin := range pmaas.plugins {
		candidate, ok := plugin.Instance.(spi.IPMAASTemplateEnginePlugin)

		if ok {
			templateEnginePlugin = candidate
			break
		}
	}

	if templateEnginePlugin == nil {
		panic("No instance IPMAASTemplateEnginePlugin available")
	}

	contentFS, _ := sourcePlugin.ContentFs()

	if contentFS == nil {
		panic(fmt.Sprintf("No fs.FS implementation available for plugin %s", sourcePlugin.PluginPath()))
	}

	updatedScripts := make([]string, len(templateInfo.Scripts))
	updatedStyles := make([]string, len(templateInfo.Styles))

	for i, script := range templateInfo.Scripts {
		updatedScripts[i] = sourcePlugin.AssetFullPath(script)
	}

	for i, style := range templateInfo.Styles {
		updatedStyles[i] = sourcePlugin.AssetFullPath(style)
	}

	updatedTemplateInfo := spi.TemplateInfo{
		Name:     templateInfo.Name,
		FuncMap:  templateInfo.FuncMap,
		Paths:    templateInfo.Paths,
		Scripts:  updatedScripts,
		Styles:   updatedStyles,
		SourceFS: contentFS,
	}

	defer func() {
		if r := recover(); r != nil {
			compiledTemplate = spi.CompiledTemplate{}
			err = errors.New(fmt.Sprintf("Panic in TemplateEnginePlugin.GetTemplate(): %v", r))
		}
	}()

	return templateEnginePlugin.GetTemplate(&updatedTemplateInfo)
}

func (pmaas *PMAAS) getEntityRenderer(_ *plugins.PluginWrapper, entityType reflect.Type) (spi.EntityRenderer, error) {
	var rendererFactory spi.EntityRendererFactory

	for _, plugin := range pmaas.plugins {
		for _, entityRendererRegistration := range plugin.EntityRenderers {
			if entityType.AssignableTo(entityRendererRegistration.EntityType) {
				rendererFactory = entityRendererRegistration.RendererFactory
			}
		}
	}

	// Did we find anything?
	if rendererFactory == nil {
		// No, return a generic renderer
		return spi.EntityRenderer{RenderFunc: genericEntityRenderer}, nil
	}

	// Use the factory we found
	return makeEntityRenderer(rendererFactory)
}

// getEntityDetailRenderer finds the detail renderer of a type of view value, and says whether there is one. Unlike a list
// renderer, there is no generic one to fall back to: a type with no detail renderer has no page.
func (pmaas *PMAAS) getEntityDetailRenderer(entityType reflect.Type) (spi.EntityRenderer, bool, error) {
	var rendererFactory spi.EntityRendererFactory

	for _, plugin := range pmaas.plugins {
		for _, registration := range plugin.EntityDetailRenderers {
			if entityType.AssignableTo(registration.EntityType) {
				rendererFactory = registration.RendererFactory
			}
		}
	}

	if rendererFactory == nil {
		return spi.EntityRenderer{}, false, nil
	}

	renderer, err := makeEntityRenderer(rendererFactory)

	return renderer, err == nil, err
}

// makeEntityRenderer calls a renderer factory, and gives the renderer a RenderFunc if it has only a streaming one.
func makeEntityRenderer(rendererFactory spi.EntityRendererFactory) (spi.EntityRenderer, error) {
	renderer, err := rendererFactory()

	if err != nil {
		return spi.EntityRenderer{}, fmt.Errorf("rendererFactory failed: %w", err)
	}

	if renderer.RenderFunc != nil {
		return renderer, nil
	}

	if renderer.StreamingRenderFunc != nil {
		wrapperFunc := func(entity any) (string, error) {
			var buffer bytes.Buffer
			err := renderer.StreamingRenderFunc(&buffer, entity)

			if err != nil {
				return "", fmt.Errorf("error executing StreamingEntityRenderFunc: %v", err)
			}

			return buffer.String(), nil
		}

		return spi.EntityRenderer{
				RenderFunc:          wrapperFunc,
				StreamingRenderFunc: renderer.StreamingRenderFunc,
				Styles:              renderer.Styles,
				Scripts:             renderer.Scripts},
			nil
	}

	return spi.EntityRenderer{},
		fmt.Errorf("invalid EntityRenderer instance, both RenderFunc and StreamingRenderFunc are nil")
}

type stubFactoryResult struct {
	stub any
	err  error
}

func (pmaas *PMAAS) registerEntity(
	sourcePlugin *plugins.PluginWrapper,
	uniqueData string,
	entityType reflect.Type,
	name string,
	stubFactoryFn spi.EntityStubFactoryFunc) (string, error) {
	id := fmt.Sprintf("%s_%s_%s", sourcePlugin.PluginType.PkgPath(), sourcePlugin.PluginType.Name(), uniqueData)
	id = strings.ReplaceAll(id, " ", "_")

	// A nil stubFactoryFn means the entity has no stub; keep the wrapper nil too, so consumers'
	// "StubFactoryFn != nil" checks work instead of hitting a nil call on the plugin goroutine.
	var wrappedStubFactory spi.EntityStubFactoryFunc

	if stubFactoryFn != nil {
		wrappedStubFactory = func() (any, error) {
			resultCh := make(chan stubFactoryResult)
			err := sourcePlugin.ExecInternal(func() {
				stub, factoryErr := stubFactoryFn()
				resultCh <- stubFactoryResult{stub: stub, err: factoryErr}
				close(resultCh)
			})

			if err != nil {
				return nil, fmt.Errorf("stub creation failed, unable to execute stubFactory on plugin goroutine: %v", err)
			}

			result := <-resultCh

			return result.stub, result.err
		}
	}

	err := pmaas.entityManager.AddEntity(id, entityType, wrappedStubFactory)

	if err != nil {
		return "", err
	}

	pmaas.setEntityInfo(id, &entityInfo{name: name, entityType: entityType, owner: sourcePlugin})

	event := events.EntityRegisteredEvent{EntityEvent: events.EntityEvent{Id: id, EntityType: entityType, Name: name}, StubFactoryFn: wrappedStubFactory}
	err = pmaas.eventManager.BroadcastEvent(pmaas.selfType, PmaasServerPmaasEntityId, event)

	if err != nil {
		pmaas.log.Error("unable to broadcast", "event", event, "error", err)
	}

	return id, nil
}

func (pmaas *PMAAS) deregisterEntity(_ *plugins.PluginWrapper, id string) error {
	entityRecord, err := pmaas.entityManager.GetEntity(id)

	if err != nil {
		return fmt.Errorf("deregisterEntity failed, unable to get entity %s: %v", id, err)
	}

	err = pmaas.entityManager.RemoveEntity(id)

	if err != nil {
		return fmt.Errorf("deregisterEntity failed, unable to remove entity %s: %v", id, err)
	}

	pmaas.removeEntityInfo(id)

	event := events.EntityDeregisteredEvent{EntityEvent: events.EntityEvent{Id: id, EntityType: entityRecord.GetEntityType()}}
	err = pmaas.eventManager.BroadcastEvent(pmaas.selfType, PmaasServerPmaasEntityId, event)

	if err != nil {
		pmaas.log.Error("unable to broadcast", "event", event, "error", err)
	}

	return nil
}

func (pmaas *PMAAS) broadcastEvent(sourcePlugin *plugins.PluginWrapper, sourceEntityId string, event any) error {
	return pmaas.eventManager.BroadcastEvent(sourcePlugin.PluginType, sourceEntityId, event)
}

func (pmaas *PMAAS) registerEventReceiver(
	sourcePlugin *plugins.PluginWrapper,
	predicate events.EventPredicate,
	receiver events.EventReceiver) (int, error) {
	return pmaas.eventManager.AddReceiver(sourcePlugin, predicate, receiver)
}

func (pmaas *PMAAS) deregisterEventReceiver(
	_ *plugins.PluginWrapper, handle int) error {
	return pmaas.eventManager.RemoveReceiver(handle)
}

func (pmaas *PMAAS) getEntities(
	predicate func(info *entity.RegisteredEntityInfo) bool) ([]entity.RegisteredEntityInfo, error) {
	registrations, err := pmaas.entityManager.FindEntities(predicate)

	if err != nil {
		return nil, fmt.Errorf("getEntities failed: %w", err)
	}

	result := make([]entity.RegisteredEntityInfo, len(registrations))

	for i, registration := range registrations {
		result[i] = entity.RegisteredEntityInfo{
			Id:            registration.GetId(),
			EntityType:    registration.GetEntityType(),
			Name:          pmaas.entityName(registration.GetId()),
			StubFactoryFn: registration.GetStubFactoryFn(),
		}
	}

	return result, nil
}

func (pmaas *PMAAS) assertEntityType(entityId string, entityType reflect.Type) error {
	entityRegistration, err := pmaas.entityManager.GetEntity(entityId)

	if err != nil {
		return fmt.Errorf("assertEntityType failed, unable to get entity %s: %v", entityId, err)
	}

	actualEntityType := entityRegistration.GetEntityType()
	if !actualEntityType.AssignableTo(entityType) {
		return fmt.Errorf("assertEntityType failed, entity %s is a %s not a %s",
			entityId, actualEntityType, entityType)
	}

	return nil
}

/*
func (pmaas *PMAAS) invokeOnEntity(entityId string, function func(entity any)) error {
	entityRegistration, err := pmaas.entityManager.GetEntity(entityId)

	if err != nil {
		return fmt.Errorf("invokeOnEntity failed, unable to get entity %s: %v", entityId, err)
	}

	invocationHandler := entityRegistration.GetInvocationHandler()

	if invocationHandler == nil {
		return fmt.Errorf("invokeOnEntity failed, invocation handler for entity %s is nil", entityId)
	}

	err = invocationHandler(function)

	if err != nil {
		return fmt.Errorf(
			"invokeOnEntity %s failed, plugin invocationHandler returned an error: %v",
			entityId, err)
	}

	return nil
}
*/

func (pmaas *PMAAS) loadConfig(pluginType reflect.Type, targetFactoryFunc func(string) any) (any, error) {
	return pmaas.configStore.Load(pluginType, targetFactoryFunc)
}

func (pmaas *PMAAS) saveConfig(pluginType reflect.Type, config any) error {
	return pmaas.configStore.Save(pluginType, config)
}

func (pmaas *PMAAS) enqueueOnServerGoRoutine(callbacks []func()) error {
	return pmaas.dispatcher.Dispatch(callbacks)
}

func (pmaas *PMAAS) provideTLSCertificate(
	getCertificateFunc func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error {
	if pmaas.tlsCertificateProvider != nil {
		return errors.New("a TLS certificate provider has already been registered by another plugin")
	}

	pmaas.tlsCertificateProvider = getCertificateFunc

	return nil
}

func (pmaas *PMAAS) provideRootStatusHandler(handlerFunc spi.RootStatusHandlerFunc, priorityOverride *int) error {
	if pmaas.rootStatusHandler != nil {
		return errors.New("a root status handler has already been registered by another plugin")
	}

	pmaas.rootStatusHandler = handlerFunc

	// The status page is first in the menu, the natural "home" position, because its priority is the highest, whichever plugin
	// registers it and whenever during plugin initialization that happens.
	priority := statusMenuPriority
	if priorityOverride != nil {
		priority = *priorityOverride
	}

	pmaas.menuEntries = append(pmaas.menuEntries, &spi.MenuEntry{Path: "/", Label: "Status", Priority: priority})

	return nil
}

func genericEntityRenderer(entity any) (string, error) {
	return fmt.Sprintf("<div>%T</div>", entity), nil
}

// restoreLogLevels gives the loggers the levels that were kept. Nothing having been kept yet is no cause for complaint.
func restoreLogLevels(registry *corelogging.Registry, store *configstore.ConfigStore) {
	loaded, err := store.Load(reflect.TypeOf(corelogging.Settings{}), func(string) any { return &corelogging.Settings{} })
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			registry.Logger("core").Warn("unable to read the kept log levels, using the defaults", "error", err)
		}

		return
	}

	if settings, ok := loaded.(*corelogging.Settings); ok {
		registry.Restore(*settings)
	}
}
