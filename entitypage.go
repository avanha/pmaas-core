package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/avanha/pmaas-spi"
)

// The limits on a data request, which keep a bad URL from asking the database for a year of rows (see the entity history spec,
// 3.7). A source applies its own, finer ones.
const (
	dataDefaultRange     = 24 * time.Hour
	dataMaxRange         = 400 * 24 * time.Hour
	dataDefaultMaxPoints = 500
	dataMinMaxPoints     = 2
	dataMaxMaxPoints     = 5000

	// dataTimeout is how long a data request may take, from the request to the result.
	dataTimeout = 30 * time.Second
)

// entityRoutes are the server's own routes for a single entity: its page, and the data for its charts.
func (pmaas *PMAAS) entityRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET " + spi.EntityRoutePrefix + "{id}":      pmaas.handleEntityPage,
		"GET " + spi.EntityRoutePrefix + "{id}/data": pmaas.handleEntityData,
	}
}

// viewValueType is the type a view value is rendered by: the type of what it points to, as the list renderers are found by (a
// renderer is registered for a struct, and the view holds a pointer to one).
func viewValueType(value any) reflect.Type {
	valueType := reflect.TypeOf(value)

	if valueType != nil && valueType.Kind() == reflect.Ptr {
		return valueType.Elem()
	}

	return valueType
}

// findRenderPlugin returns the plugin that draws pages, or nil.
func (pmaas *PMAAS) findRenderPlugin() spi.IPMAASRenderPlugin {
	for _, plugin := range pmaas.plugins {
		if candidate, ok := plugin.Instance.(spi.IPMAASRenderPlugin); ok {
			return candidate
		}
	}

	return nil
}

// handleEntityPage serves the page of an entity: the body its type's detail renderer makes, in the render plugin's layout. An
// entity that is unknown, has no view, or has a view of a type with no detail renderer has no page.
func (pmaas *PMAAS) handleEntityPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	result := pmaas.getEntityView(id)

	if result.Err != nil {
		pmaas.log.Warn("unable to make the view of an entity for its page", "id", id, "error", result.Err)
		http.NotFound(w, r)

		return
	}

	if result.View == nil || result.View.Value == nil {
		http.NotFound(w, r)

		return
	}

	_, hasPage, err := pmaas.getEntityDetailRenderer(viewValueType(result.View.Value))

	if err != nil {
		pmaas.log.Error("unable to make the detail renderer of an entity", "id", id, "error", err)
		http.Error(w, "unable to make the page", http.StatusInternalServerError)

		return
	}

	if !hasPage {
		http.NotFound(w, r)

		return
	}

	renderPlugin := pmaas.findRenderPlugin()

	if renderPlugin == nil {
		pmaas.log.Error("no plugin is available to draw an entity's page", "id", id)
		http.Error(w, "unable to make the page", http.StatusInternalServerError)

		return
	}

	renderPlugin.RenderDetail(w, r, spi.RenderDetailOptions{Title: result.Name},
		spi.EntityDetail{EntityId: id, Name: result.Name, Value: result.View.Value})
}

// handleEntityData serves a data source for an entity: the data of one of the charts on its page, as columnar JSON.
func (pmaas *PMAAS) handleEntityData(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	pmaas.entityInfoMu.RLock()
	info, ok := pmaas.entityInfo[id]
	pmaas.entityInfoMu.RUnlock()

	if !ok {
		http.Error(w, "no such entity", http.StatusNotFound)

		return
	}

	query := r.URL.Query()
	sourceName := query.Get("source")

	if sourceName == "" {
		http.Error(w, "the source parameter is required", http.StatusBadRequest)

		return
	}

	source := pmaas.findEntityDataSource(info.entityType, sourceName)

	if source == nil {
		http.Error(w, "no such data source", http.StatusNotFound)

		return
	}

	request, err := parseDataRequest(r, sourceName, time.Now(), pmaas.serverLocation())

	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), dataTimeout)
	defer cancel()

	request.Context = ctx

	// The source runs on the plugin's goroutine, which is how it can read the plugin's state, and returns at once: the query
	// itself runs on a goroutine of its own, which the plugin tracks.
	var resultCh <-chan spi.DataResult

	var startErr error

	if execErr := info.owner.ExecVoidFn(func() { resultCh, startErr = callDataSource(source, id, request) }); execErr != nil {
		pmaas.log.Warn("unable to run a data source on its plugin", "id", id, "source", sourceName, "error", execErr)
		http.Error(w, "the plugin is not available", http.StatusServiceUnavailable)

		return
	}

	if startErr != nil {
		pmaas.writeDataError(w, id, sourceName, startErr)

		return
	}

	select {
	case result, open := <-resultCh:
		if !open {
			pmaas.log.Error("a data source finished without a result", "id", id, "source", sourceName)
			http.Error(w, "unable to get the data", http.StatusInternalServerError)

			return
		}

		if result.Err != nil {
			pmaas.writeDataError(w, id, sourceName, result.Err)

			return
		}

		pmaas.writeDataResponse(w, id, sourceName, result.Response, request.Location)
	case <-ctx.Done():
		// The requester went away, or the time ran out. The query was given the same context, so it is stopping too, and its
		// late result goes into the channel's buffer, where nobody needs it.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			http.Error(w, "the data request took too long", http.StatusGatewayTimeout)
		}
	}
}

func (pmaas *PMAAS) findEntityDataSource(entityType reflect.Type, name string) spi.EntityDataSourceFunc {
	if entityType == nil {
		return nil
	}

	for _, plugin := range pmaas.plugins {
		for _, registration := range plugin.EntityDataSources {
			if registration.Name == name && entityType.AssignableTo(registration.EntityType) {
				return registration.Source
			}
		}
	}

	return nil
}

// callDataSource starts a data source, and takes a panic in it for an error: the plugin's goroutine is not ours to lose.
func callDataSource(
	source spi.EntityDataSourceFunc, entityId string, request spi.DataRequest) (resultCh <-chan spi.DataResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			resultCh, err = nil, fmt.Errorf("the data source panicked: %v", r)
		}
	}()

	resultCh = source(entityId, request)

	if resultCh == nil {
		err = errors.New("the data source returned no channel")
	}

	return resultCh, err
}

// parseDataRequest reads and checks the parameters of a data request. Anything out of bounds is an error, whose text is safe to
// show to the requester.
func parseDataRequest(
	r *http.Request, sourceName string, now time.Time, serverLocation *time.Location) (spi.DataRequest, error) {
	query := r.URL.Query()
	request := spi.DataRequest{Source: sourceName, MaxPoints: dataDefaultMaxPoints, Location: serverLocation}

	var err error

	request.To = now

	if value := query.Get("to"); value != "" {
		if request.To, err = parseTime(value); err != nil {
			return request, fmt.Errorf("to: %w", err)
		}
	}

	request.From = request.To.Add(-dataDefaultRange)

	if value := query.Get("from"); value != "" {
		if request.From, err = parseTime(value); err != nil {
			return request, fmt.Errorf("from: %w", err)
		}
	}

	if !request.From.Before(request.To) {
		return request, errors.New("from must be before to")
	}

	if request.To.Sub(request.From) > dataMaxRange {
		return request, fmt.Errorf("the range is longer than %d days", int(dataMaxRange/(24*time.Hour)))
	}

	if value := query.Get("maxPoints"); value != "" {
		points, err := strconv.Atoi(value)

		if err != nil || points < dataMinMaxPoints || points > dataMaxMaxPoints {
			return request, fmt.Errorf("maxPoints must be a number from %d to %d", dataMinMaxPoints, dataMaxMaxPoints)
		}

		request.MaxPoints = points
	}

	if value := query.Get("tz"); value != "" {
		location, err := time.LoadLocation(value)

		// "Local" is the server's zone, which is not a name the requester or a database could use.
		if err != nil || value == "Local" {
			return request, errors.New("tz is not a time zone name")
		}

		request.Location = location
	}

	return request, nil
}

// parseTime reads a time as UTC epoch seconds, which may have a fraction, or as an RFC 3339 time.
func parseTime(value string) (time.Time, error) {
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds < 0 || seconds > 1e11 {
			return time.Time{}, errors.New("not a time")
		}

		whole := int64(seconds)

		return time.Unix(whole, int64((seconds-float64(whole))*1e9)), nil
	}

	parsed, err := time.Parse(time.RFC3339, value)

	if err != nil {
		return time.Time{}, errors.New("not a time (epoch seconds or RFC 3339)")
	}

	return parsed, nil
}

// writeDataError answers a failed data request. What it says is only what the requester may know: the failure's text is logged.
func (pmaas *PMAAS) writeDataError(w http.ResponseWriter, id string, sourceName string, err error) {
	switch {
	case errors.Is(err, spi.ErrDataBadRequest):
		http.Error(w, "the request is not one this data source can answer", http.StatusBadRequest)
	case errors.Is(err, spi.ErrDataNotFound):
		http.Error(w, "no such entity or data source", http.StatusNotFound)
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "the data request took too long", http.StatusGatewayTimeout)
	case errors.Is(err, context.Canceled):
		// The requester went away.
	default:
		pmaas.log.Error("a data source failed", "id", id, "source", sourceName, "error", err)
		http.Error(w, "unable to get the data", http.StatusInternalServerError)
	}
}

// dataEnvelope is what a data request answers: the source's response, and the time zone its days were taken in, so that a chart
// can draw its axes in the same zone.
type dataEnvelope struct {
	spi.DataResponse

	// TimeZone is an IANA name, and absent when the server has none (see resolveZone).
	TimeZone string `json:"timeZone,omitempty"`
}

func (pmaas *PMAAS) writeDataResponse(
	w http.ResponseWriter, id string, sourceName string, response spi.DataResponse, zone *time.Location) {
	if response.Times == nil {
		response.Times = []float64{}
	}

	if response.Columns == nil {
		response.Columns = []spi.DataColumn{}
	}

	for _, column := range response.Columns {
		if len(column.Values) != len(response.Times) {
			pmaas.log.Error("a data source made a column that does not line up with its times",
				"id", id, "source", sourceName, "column", column.Name, "values", len(column.Values), "times", len(response.Times))
			http.Error(w, "unable to get the data", http.StatusInternalServerError)

			return
		}
	}

	envelope := dataEnvelope{DataResponse: response}

	if zone != nil && zone != time.Local && zone.String() != "Local" {
		envelope.TimeZone = zone.String()
	}

	body, err := json.Marshal(envelope)

	if err != nil {
		pmaas.log.Error("unable to encode a data response", "id", id, "source", sourceName, "error", err)
		http.Error(w, "unable to get the data", http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	if _, err := w.Write(body); err != nil {
		pmaas.log.Warn("unable to write a data response", "id", id, "source", sourceName, "error", err)
	}
}
