package core

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"reflect"

	"github.com/avanha/pmaas-core/internal/plugins"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/entity"
	"github.com/avanha/pmaas-spi/events"
	"github.com/avanha/pmaas-spi/logging"
)

// containerAdapter is an implementation of spi.IPMAASContainer.  It wraps the reference to the
// PMAAS server along with the plugin instance and its config.  This allows us to track the
// plugin calling into the PMAAS server.
type containerAdapter struct {
	pmaas  *PMAAS
	target *plugins.PluginWrapper
}

// Force implementation of IPMAASContainer
var _ spi.IPMAASContainer = (*containerAdapter)(nil)

func (ca *containerAdapter) RouteFullPath(relativePath string) string {
	return ca.target.RouteFullPath(relativePath)
}

func (ca *containerAdapter) AssetFullPath(relativePath string) string {
	return ca.target.AssetFullPath(relativePath)
}

func (ca *containerAdapter) AddRoute(path string, handlerFunc http.HandlerFunc) {
	ca.AddRouteWithOptions(
		path,
		handlerFunc,
		&spi.HttpHandlerOptions{
			SupportsXsrfValidation: true,
		})
}

// AddRouteWithOptions namespaced path under this plugin's own "/plugins/<ShortName>/" prefix (see
// spi.PluginFullPath) and, based on options, records it in the server's navigation menu registry.
func (ca *containerAdapter) AddRouteWithOptions(path string, handlerFunc http.HandlerFunc,
	options *spi.HttpHandlerOptions) {
	pluginShortName := ca.target.ShortName()
	fullPath := ca.target.RouteFullPath(path)

	registration := plugins.HttpHandlerRegistration{
		Pattern:                fullPath,
		HandlerFunc:            handlerFunc,
		SupportsXsrfValidation: options.SupportsXsrfValidation,
		RequiresXsrfValidation: options.RequiresXsrfValidation,
	}

	ca.target.HttpHandlers = append(ca.target.HttpHandlers, registration)

	ca.pmaas.registerMenuRoute(pluginShortName, fullPath, path, options, ca.target.Config.MenuPriority)
}

func (ca *containerAdapter) AddJsonRoute(
	path string,
	requestFactoryFunc spi.RequestObjectFactoryFunc,
	handlerFunc spi.JsonHandlerFunc) {
	ca.AddRouteWithOptions(
		path,
		func(w http.ResponseWriter, r *http.Request) {
			request := requestFactoryFunc()

			// Parse the request body if there is one
			if r.ContentLength != 0 && r.Header.Get("Content-Type") == "application/json" {
				err := json.NewDecoder(r.Body).Decode(request)

				if err != nil {
					ca.pmaas.logRegistry.PluginLogger(ca.target.ShortName()).Warn("unable to parse the request body",
						"method", r.Method, "path", r.URL.Path, "error", err)
					http.Error(w, "Failed to parse request body", http.StatusBadRequest)
					return
				}
			}

			jsonResponse, err := handlerFunc(w, r, request)

			if err != nil {
				// The caller gets this in the response, but whoever runs the server doesn't see responses.
				ca.pmaas.logRegistry.PluginLogger(ca.target.ShortName()).Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
				http.Error(w, fmt.Sprintf("Failed to handle request: %v", err), http.StatusInternalServerError)
				return
			}

			w.Header().Set("Content-Type", "application/json")

			err = json.NewEncoder(w).Encode(jsonResponse)

			if err != nil {
				http.Error(w, "Failed to encode response", http.StatusInternalServerError)
				return
			}
		},
		&spi.HttpHandlerOptions{
			RequiresXsrfValidation: true,
			SupportsXsrfValidation: true,
		})
}

func (ca *containerAdapter) GetMenu() []spi.MenuEntry {
	return ca.pmaas.getMenu()
}

func (ca *containerAdapter) BroadcastEvent(sourceEntityId string, event any) error {
	return ca.pmaas.broadcastEvent(ca.target, sourceEntityId, event)
}

func (ca *containerAdapter) RegisterEntityRenderer(entityType reflect.Type, rendererFactory spi.EntityRendererFactory) {
	registration := plugins.EntityRendererRegistration{
		EntityType:      entityType,
		RendererFactory: rendererFactory,
	}
	ca.target.EntityRenderers = append(ca.target.EntityRenderers, registration)
}

func (ca *containerAdapter) RegisterEntityDetailRenderer(entityType reflect.Type, rendererFactory spi.EntityRendererFactory) {
	ca.target.EntityDetailRenderers = append(ca.target.EntityDetailRenderers, plugins.EntityRendererRegistration{
		EntityType:      entityType,
		RendererFactory: rendererFactory,
	})
}

func (ca *containerAdapter) GetEntityDetailRenderer(entityType reflect.Type) (spi.EntityRenderer, bool, error) {
	return ca.pmaas.getEntityDetailRenderer(entityType)
}

func (ca *containerAdapter) RegisterEntityDataSource(entityType reflect.Type, name string, source spi.EntityDataSourceFunc) {
	ca.target.EntityDataSources = append(ca.target.EntityDataSources, plugins.EntityDataSourceRegistration{
		EntityType: entityType,
		Name:       name,
		Source:     source,
	})
}

func (ca *containerAdapter) RenderList(w http.ResponseWriter, r *http.Request, options spi.RenderListOptions, items []interface{}) {
	ca.pmaas.renderList(ca.target, w, r, options, items)
}

func (ca *containerAdapter) GetTemplate(templateInfo *spi.TemplateInfo) (spi.CompiledTemplate, error) {
	return ca.pmaas.getTemplate(ca.target, templateInfo)
}

func (ca *containerAdapter) GetEntityRenderer(entityType reflect.Type) (spi.EntityRenderer, error) {
	return ca.pmaas.getEntityRenderer(ca.target, entityType)
}

func (ca *containerAdapter) EnableStaticContent(staticContentDir string) {
	ca.target.StaticContentDir = staticContentDir
}

func (ca *containerAdapter) GetBaseUrl(r *http.Request) (string, error) {
	return ca.pmaas.getBaseUrl(r)
}

func (ca *containerAdapter) ProvideContentFS(contentFS fs.FS, prefix string) {
	if prefix == "" {
		ca.target.ContentFS = contentFS
	} else {
		subFS, err := fs.Sub(contentFS, prefix)

		if err != nil {
			panic(fmt.Sprintf("Can't create SubFS instance: %v", err))
		}

		ca.target.ContentFS = subFS
	}
}

func (ca *containerAdapter) RegisterEntity(
	uniqueData string, entityType reflect.Type,
	name string,
	stubFactoryFn spi.EntityStubFactoryFunc) (string, error) {
	return ca.pmaas.registerEntity(ca.target, uniqueData, entityType, name, stubFactoryFn)
}

func (ca *containerAdapter) RegisterEntityView(entityId string, view spi.EntityViewFunc) error {
	return ca.pmaas.registerEntityView(ca.target, entityId, view)
}

func (ca *containerAdapter) GetEntityViews(entityIds []string) []spi.EntityViewResult {
	return ca.pmaas.getEntityViews(entityIds)
}

func (ca *containerAdapter) DeregisterEntity(id string) error {
	return ca.pmaas.deregisterEntity(ca.target, id)
}

func (ca *containerAdapter) RegisterEventReceiver(
	predicate events.EventPredicate,
	receiver events.EventReceiver) (int, error) {
	return ca.pmaas.registerEventReceiver(ca.target, predicate, receiver)
}

func (ca *containerAdapter) DeregisterEventReceiver(handle int) error {
	return ca.pmaas.deregisterEventReceiver(ca.target, handle)
}

func (ca *containerAdapter) ExecOnPluginGoRoutine(f func()) error {
	return ca.target.ExecVoidFn(f)
}

func (ca *containerAdapter) EnqueueOnPluginGoRoutine(f func()) error {
	return ca.target.ExecInternal(f)
}

func (ca *containerAdapter) EnqueueOnServerGoRoutine(f []func()) error {
	return ca.pmaas.enqueueOnServerGoRoutine(f)
}

func (ca *containerAdapter) GetEntities(
	predicate func(info *entity.RegisteredEntityInfo) bool) ([]entity.RegisteredEntityInfo, error) {
	return ca.pmaas.getEntities(predicate)
}

func (ca *containerAdapter) AssertEntityType(pmaasEntityId string, entityType reflect.Type) error {
	return ca.pmaas.assertEntityType(pmaasEntityId, entityType)
}

func (ca *containerAdapter) InvokeOnEntity(_ string, _ func(entity any)) error {
	//return ca.pmaas.invokeOnEntity(entityId, function)
	panic("not implemented")
}

func (ca *containerAdapter) ClosedCallbackChannel() chan func() {
	return ca.pmaas.closedCallbackChannel
}

func (ca *containerAdapter) LoadConfig(targetFactoryFunc func(string) any) (any, error) {
	return ca.pmaas.loadConfig(ca.target.PluginType, targetFactoryFunc)
}

func (ca *containerAdapter) SaveConfig(config any) error {
	return ca.pmaas.saveConfig(ca.target.PluginType, config)
}

func (ca *containerAdapter) ProvideTLSCertificate(
	getCertificateFunc func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error {
	return ca.pmaas.provideTLSCertificate(getCertificateFunc)
}

func (ca *containerAdapter) ProvideRootStatusHandler(handlerFunc spi.RootStatusHandlerFunc) error {
	return ca.pmaas.provideRootStatusHandler(handlerFunc, ca.target.Config.MenuPriority)
}

func (ca *containerAdapter) DeclareHistoryProvider() {
	ca.pmaas.historyProviderDeclared.Store(true)
}

func (ca *containerAdapter) HistoryProviderDeclared() bool {
	return ca.pmaas.historyProviderDeclared.Load()
}

// Logger and LogController make the container a logging.Provider.
var _ logging.Provider = (*containerAdapter)(nil)

func (ca *containerAdapter) Logger(names ...string) *slog.Logger {
	return ca.pmaas.logRegistry.PluginLogger(ca.target.ShortName(), names...)
}

func (ca *containerAdapter) LogController() logging.Controller {
	return ca.pmaas.logRegistry
}
