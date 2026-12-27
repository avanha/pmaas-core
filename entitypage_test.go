package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avanha/pmaas-core/internal/plugins"
	"github.com/avanha/pmaas-spi"
)

type sensorEntity struct{}
type otherEntity struct{}

var sensorType = reflect.TypeFor[sensorEntity]()

// fakeRenderPlugin is the plugin that draws pages: it records what it was asked to draw.
type fakeRenderPlugin struct {
	spi.IPMAASRenderPlugin

	mu      sync.Mutex
	options spi.RenderDetailOptions
	detail  spi.EntityDetail
	calls   int
}

func (f *fakeRenderPlugin) RenderDetail(w http.ResponseWriter, _ *http.Request, options spi.RenderDetailOptions, detail spi.EntityDetail) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.options, f.detail, f.calls = options, detail, f.calls+1
	_, _ = w.Write([]byte("detail page of " + detail.EntityId))
}

type pageFixture struct {
	p      *PMAAS
	owner  *fakeOwner
	render *fakeRenderPlugin
}

// newPageFixture makes a server with one entity of type sensorEntity, called "s1", whose view value is a *sensorValue.
func newPageFixture(t *testing.T) *pageFixture {
	t.Helper()

	f := &pageFixture{owner: &fakeOwner{short: "env"}, render: &fakeRenderPlugin{}}
	f.p = &PMAAS{entityInfo: map[string]*entityInfo{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	f.p.plugins = []*plugins.PluginWrapper{{Instance: f.render}, {}}
	f.p.setEntityInfo("s1", &entityInfo{
		name: "Sensor One", entityType: sensorType, owner: f.owner,
		view: func() (spi.EntityView, error) { return spi.EntityView{Value: &sensorValue{Name: "Sensor One"}}, nil },
	})

	return f
}

type sensorValue struct{ Name string }

func (f *pageFixture) addDataSource(name string, source spi.EntityDataSourceFunc) {
	f.p.plugins[1].EntityDataSources = append(f.p.plugins[1].EntityDataSources,
		plugins.EntityDataSourceRegistration{EntityType: sensorType, Name: name, Source: source})
}

func (f *pageFixture) addDetailRenderer() {
	f.p.plugins[1].EntityDetailRenderers = append(f.p.plugins[1].EntityDetailRenderers, plugins.EntityRendererRegistration{
		EntityType: reflect.TypeFor[sensorValue](),
		RendererFactory: func() (spi.EntityRenderer, error) {
			return spi.EntityRenderer{RenderFunc: func(any) (string, error) { return "", nil }}, nil
		},
	})
}

func (f *pageFixture) getData(rawQuery string) *httptest.ResponseRecorder {
	return f.getDataWith(context.Background(), "s1", rawQuery)
}

func (f *pageFixture) getDataWith(ctx context.Context, id string, rawQuery string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/entity/"+id+"/data?"+rawQuery, nil).WithContext(ctx)
	request.SetPathValue("id", id)
	recorder := httptest.NewRecorder()
	f.p.handleEntityData(recorder, request)

	return recorder
}

func (f *pageFixture) getPage(id string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/entity/"+id, nil)
	request.SetPathValue("id", id)
	recorder := httptest.NewRecorder()
	f.p.handleEntityPage(recorder, request)

	return recorder
}

// resultOf makes a source whose result is already waiting.
func resultOf(result spi.DataResult) spi.EntityDataSourceFunc {
	return func(string, spi.DataRequest) <-chan spi.DataResult {
		ch := make(chan spi.DataResult, 1)
		ch <- result
		close(ch)

		return ch
	}
}

func TestEntityPage_IsServedByTheRenderPluginWithTheViewValueIdAndName(t *testing.T) {
	f := newPageFixture(t)
	f.addDetailRenderer()

	response := f.getPage("s1")

	if response.Code != http.StatusOK || response.Body.String() != "detail page of s1" {
		t.Fatalf("%d %q", response.Code, response.Body.String())
	}

	value, ok := f.render.detail.Value.(*sensorValue)

	if !ok || value.Name != "Sensor One" || f.render.detail.EntityId != "s1" || f.render.detail.Name != "Sensor One" ||
		f.render.options.Title != "Sensor One" {
		t.Errorf("%+v %+v", f.render.detail, f.render.options)
	}
}

func TestEntityPage_HasNoPageForAnUnknownEntityAnEntityWithoutAViewOrATypeWithoutADetailRenderer(t *testing.T) {
	f := newPageFixture(t)

	if f.getPage("s1").Code != http.StatusNotFound {
		t.Error("a type with no detail renderer has no page")
	}

	f.addDetailRenderer()

	if f.getPage("nobody").Code != http.StatusNotFound {
		t.Error("an unknown entity has no page")
	}

	f.p.setEntityInfo("noview", &entityInfo{name: "No View", entityType: sensorType, owner: f.owner})

	if f.getPage("noview").Code != http.StatusNotFound {
		t.Error("an entity with no view has no page")
	}

	f.p.setEntityInfo("badview", &entityInfo{name: "Bad", entityType: sensorType, owner: f.owner,
		view: func() (spi.EntityView, error) { return spi.EntityView{}, errors.New("secret internals") }})

	response := f.getPage("badview")

	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "secret") {
		t.Errorf("%d %q", response.Code, response.Body.String())
	}

	if f.render.calls != 0 {
		t.Error("nothing was drawn")
	}
}

func TestEntityPage_AFailingRendererFactoryIsAServerErrorThatSaysLittle(t *testing.T) {
	f := newPageFixture(t)
	f.p.plugins[1].EntityDetailRenderers = []plugins.EntityRendererRegistration{{
		EntityType: reflect.TypeFor[sensorValue](),
		RendererFactory: func() (spi.EntityRenderer, error) {
			return spi.EntityRenderer{}, errors.New("template path /etc/secret missing")
		},
	}}

	response := f.getPage("s1")

	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "secret") {
		t.Errorf("%d %q", response.Code, response.Body.String())
	}
}

func TestEntityData_ReturnsTheSourcesColumnsAsJsonWithNullsForGaps(t *testing.T) {
	f := newPageFixture(t)
	values := spi.Values([]float64{20.5, nan(), 21})
	f.addDataSource("climate", resultOf(spi.DataResult{Response: spi.DataResponse{
		Times:   []float64{1000, 1300.5, 1600},
		Columns: []spi.DataColumn{{Name: "temperature", Unit: "C", Values: values}},
	}}))

	response := f.getData("source=climate")

	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" ||
		response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", response.Code, response.Header())
	}

	var decoded map[string]any

	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}

	if body := response.Body.String(); !strings.Contains(body, `"values":[20.5,null,21]`) ||
		!strings.Contains(body, `"times":[1000,1300.5,1600]`) || !strings.Contains(body, `"unit":"C"`) {
		t.Errorf("unexpected body %s", body)
	}
}

func nan() float64 {
	zero := 0.0

	return zero / zero
}

func TestEntityData_AnEmptyResponseHasEmptyArraysNotNulls(t *testing.T) {
	f := newPageFixture(t)
	f.addDataSource("climate", resultOf(spi.DataResult{}))

	if body := f.getData("source=climate").Body.String(); body != `{"times":[],"columns":[]}` {
		t.Errorf("unexpected body %s", body)
	}
}

func TestEntityData_GivesTheSourceTheCheckedRequestAndTheEntityId(t *testing.T) {
	f := newPageFixture(t)

	var gotId string

	var got spi.DataRequest

	f.addDataSource("climate", func(id string, request spi.DataRequest) <-chan spi.DataResult {
		gotId, got = id, request

		return resultOf(spi.DataResult{})(id, request)
	})

	response := f.getData("source=climate&from=1700000000&to=1700086400&maxPoints=300&tz=America/New_York")

	if response.Code != http.StatusOK {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}

	if gotId != "s1" || got.Source != "climate" || got.From.Unix() != 1700000000 || got.To.Unix() != 1700086400 ||
		got.MaxPoints != 300 || got.Location.String() != "America/New_York" || got.Context == nil {
		t.Errorf("%q %+v", gotId, got)
	}

	if f.owner.ran != 1 {
		t.Errorf("the source must run on the plugin's goroutine, ran %d times", f.owner.ran)
	}
}

func TestEntityData_DefaultsToTheLastDayAndTheServersZone(t *testing.T) {
	f := newPageFixture(t)

	var got spi.DataRequest

	f.addDataSource("climate", func(id string, request spi.DataRequest) <-chan spi.DataResult {
		got = request

		return resultOf(spi.DataResult{})(id, request)
	})

	before := time.Now()
	f.getData("source=climate")

	if got.To.Before(before) || got.To.Sub(got.From) != 24*time.Hour || got.MaxPoints != 500 || got.Location != time.Local {
		t.Errorf("%+v", got)
	}
}

func TestEntityData_RejectsWhatIsOutOfBounds(t *testing.T) {
	f := newPageFixture(t)
	f.addDataSource("climate", resultOf(spi.DataResult{}))

	for name, query := range map[string]string{
		"no source":           "",
		"from not a time":     "source=climate&from=yesterday",
		"to not a time":       "source=climate&to=-5",
		"from after to":       "source=climate&from=2000&to=1000",
		"range too long":      "source=climate&from=1000000000&to=1700000000",
		"maxPoints too small": "source=climate&maxPoints=1",
		"maxPoints too large": "source=climate&maxPoints=100000",
		"maxPoints not a num": "source=climate&maxPoints=lots",
		"tz not a zone":       "source=climate&tz=Mars/Olympus",
		"tz Local":            "source=climate&tz=Local",
	} {
		if code := f.getData(query).Code; code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, code)
		}
	}
}

func TestEntityData_AnUnknownEntityOrSourceOrATypeWithoutTheSourceIsNotFound(t *testing.T) {
	f := newPageFixture(t)
	f.addDataSource("climate", resultOf(spi.DataResult{}))
	f.p.setEntityInfo("other", &entityInfo{name: "Other", entityType: reflect.TypeFor[otherEntity](), owner: f.owner})

	if f.getDataWith(context.Background(), "nobody", "source=climate").Code != http.StatusNotFound {
		t.Error("unknown entity")
	}

	if f.getData("source=signal").Code != http.StatusNotFound {
		t.Error("unknown source")
	}

	if f.getDataWith(context.Background(), "other", "source=climate").Code != http.StatusNotFound {
		t.Error("sources are registered by entity type, so another type does not have it")
	}
}

func TestEntityData_MapsFailuresToStatusesWithoutLeakingTheirText(t *testing.T) {
	cases := map[string]struct {
		err  error
		code int
	}{
		"bad request": {fmt.Errorf("%w: range too wide /secret", spi.ErrDataBadRequest), http.StatusBadRequest},
		"not found":   {fmt.Errorf("%w: /secret", spi.ErrDataNotFound), http.StatusNotFound},
		"other":       {errors.New("pq: password authentication failed for user secret"), http.StatusInternalServerError},
		"timeout":     {context.DeadlineExceeded, http.StatusGatewayTimeout},
	}

	for name, c := range cases {
		f := newPageFixture(t)
		f.addDataSource("climate", resultOf(spi.DataResult{Err: c.err}))

		response := f.getData("source=climate")

		if response.Code != c.code || strings.Contains(response.Body.String(), "secret") {
			t.Errorf("%s: %d %q", name, response.Code, response.Body.String())
		}
	}
}

func TestEntityData_APanicOrANilChannelOrAClosedChannelIsAServerError(t *testing.T) {
	sources := map[string]spi.EntityDataSourceFunc{
		"panic": func(string, spi.DataRequest) <-chan spi.DataResult { panic("secret boom") },
		"nil":   func(string, spi.DataRequest) <-chan spi.DataResult { return nil },
		"closed": func(string, spi.DataRequest) <-chan spi.DataResult {
			ch := make(chan spi.DataResult)
			close(ch)
			return ch
		},
	}

	for name, source := range sources {
		f := newPageFixture(t)
		f.addDataSource("climate", source)

		response := f.getData("source=climate")

		if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "secret") {
			t.Errorf("%s: %d %q", name, response.Code, response.Body.String())
		}
	}
}

func TestEntityData_AColumnThatDoesNotLineUpWithTheTimesIsAServerError(t *testing.T) {
	f := newPageFixture(t)
	f.addDataSource("climate", resultOf(spi.DataResult{Response: spi.DataResponse{
		Times:   []float64{1, 2, 3},
		Columns: []spi.DataColumn{{Name: "temperature", Values: spi.Values([]float64{1, 2})}},
	}}))

	if code := f.getData("source=climate").Code; code != http.StatusInternalServerError {
		t.Errorf("got %d", code)
	}
}

func TestEntityData_APluginThatCannotRunItIsUnavailable(t *testing.T) {
	f := newPageFixture(t)
	f.addDataSource("climate", resultOf(spi.DataResult{}))
	f.owner.fail = errors.New("mailbox closed")

	if code := f.getData("source=climate").Code; code != http.StatusServiceUnavailable {
		t.Errorf("got %d", code)
	}
}

func TestEntityData_StopsWaitingWhenTheRequesterGoesAwayAndTheLateResultIsHarmless(t *testing.T) {
	f := newPageFixture(t)
	late := make(chan spi.DataResult, 1)
	f.addDataSource("climate", func(string, spi.DataRequest) <-chan spi.DataResult { return late })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		f.getDataWith(ctx, "s1", "source=climate")
		close(done)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the handler kept waiting for a requester that left")
	}

	late <- spi.DataResult{} // The query finishes after: it must not block.
}

func TestEntityRoutes_AreTheEntityPageAndItsData(t *testing.T) {
	routes := (&PMAAS{}).entityRoutes()

	if len(routes) != 2 || routes["GET /entity/{id}"] == nil || routes["GET /entity/{id}/data"] == nil {
		t.Errorf("%v", routes)
	}
}

// An entity's id begins with the path of its plugin's package, so it has slashes in it. The routes must find it by the escaped id the
// links use, and give the handlers the id as it was.
func TestEntityRoutes_FindAnEntityWhoseIdHasSlashesByItsEscapedPath(t *testing.T) {
	f := newPageFixture(t)
	id := "github.com/avanha/pmaas-plugin-environment_environment_WirelessThermometer_1"
	f.p.setEntityInfo(id, &entityInfo{name: "Patio", entityType: sensorType, owner: f.owner})

	var gotId string

	f.addDataSource("climate", func(entityId string, request spi.DataRequest) <-chan spi.DataResult {
		gotId = entityId

		return resultOf(spi.DataResult{})(entityId, request)
	})

	mux := http.NewServeMux()

	for pattern, handler := range f.p.entityRoutes() {
		mux.HandleFunc(pattern, handler)
	}

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, spi.EntityDataPath(id, "climate"), nil))

	if recorder.Code != http.StatusOK || gotId != id {
		t.Errorf("%d, the source was given %q", recorder.Code, gotId)
	}
}
