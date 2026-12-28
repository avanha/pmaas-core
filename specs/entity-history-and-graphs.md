# Entity history, state restore, and graphs

Status: **design agreed, not yet implemented.** Written so work can resume from this file if a session is lost.
Where something is an assumption rather than something read in the code, it is marked **(verify)**.

## 1. Goals

1. **Restore state.** An entity that keeps state in memory (the thermometers' high/low for the day, netmon's last
   online/offline event times and its hour of transfer history) can rebuild it from the database after a restart.
2. **Look-back.** An entity can ask for its past data over a time range, with the database doing the filtering,
   grouping and aggregation so little data is transferred.
3. **Graphs.** A single-entity page, reached by entity id, shows interactive graphs of the entity's history.
4. **Database-agnostic callers.** Entity plugins never see SQL or a vendor. Only PostgreSQL is supported now, and
   no other database is planned yet, but every vendor-specific piece lives in `pmaas-plugin-dblog`, behind a seam.

## 2. What exists today

- `pmaas-spi/tracking/tracking.go`: `Trackable` (a `TrackingConfig()` and a `Data()` sample), `HistoryAwareTrackable`
  (adds `SetHistoryRepo`), and `TrackableHistoryRepo` with two methods, `GetHistory()` (a channel of `DataSample`, no
  parameters) and `GetMostRecentSample()`. These are stubs; the details were never worked out.
- `pmaas-plugin-dblog` is the tracker. It polls each `Trackable`, creates a table named after the entity from
  the data struct's `track:"always|onchange[,nullable][,name=..][,dataType=..][,maxLength=..]"` tags, and inserts one
  row per poll through a single writer goroutine with a retry queue. Tables have an id primary key; the
  `lastupdatetime` index is created by hand (see its README).
- dblog hands every history-aware entity a thread-safe stub (`trackableWrapper.Stub`) via `SetHistoryRepo`. The
  stub's `GetHistory` and `GetMostRecentSample` both return `errors.New("not implemented")` in
  `trackableWrapper.TrackableWrapper`.
- Only netmon's `Host` is history-aware, and it only calls `GetMostRecentSample()` (which fails with a warning today).
  The thermometers (`pmaas-plugin-environment`) are `Trackable` but not history-aware.
- **How `onchange` is written** (`pmaas-plugin-dblog/internal/writer/dbwriter.go`, `filterOnChangeArgs`): the writer
  keeps the previous row's args in memory per table and writes NULL for any `onchange` column equal to the previous
  value. The previous args are only in memory, so **the first row after every process start has every value**.
- **How pages assemble entity snapshots** (the groups page): a plugin calls `RegisterEntityView(id, viewFn)`;
  a page handler calls `GetEntityViews(ids)`; the view is plain data built on the owning plugin's goroutine, and the
  view value's type selects the renderer (`RegisterEntityRenderer`). `InvokeOnEntity` also exists.

## 3. Design

### 3.1 The history query (pmaas-spi/tracking)

The SPI describes what the caller wants and contains no SQL.

- A **time range** (`From`, `To`; zero `To` means now), a **row limit**, and an **order**.
- The **fields** wanted, named by the tracked struct's own field names, or the `name=` override from the tag.
  dblog maps them to columns, validates them against the entity's schema, and passes values as parameters.
  Callers' strings are never concatenated into SQL.
- Optional **bucketing** (a duration, or a calendar day in a named time zone, see 3.2 item 4) with a per-field
  **aggregate** (min, max, avg, last, count, sum).
- Calls take a `context.Context`, so a closed browser connection cancels the query.
- Results are plain immutable data (see the actor-boundary memory). They carry a `Truncated` flag when dblog's
  row cap was hit. Results are slices, not channels.
- The repo offers these operations, replacing the two stub methods: **as-of**, **range** (with carry-forward and
  optional bucketing) and **transitions**, all described in 3.2. `GetMostRecentSample()` stays as as-of "now".

Two result shapes, because the two uses differ:

- **State restore returns the entity's own struct.** dblog rebuilds it by reflection from `Schema.DataStructType`
  and the `track` tags. Reflection cannot undo fields that `InsertArgFactoryFn` flattens on insert (netmon's
  address lists are the likely case), so add an optional symmetric restore hook for non-scalar fields. Netmon's
  address lists are joined with commas, and NULL when empty, which is reversible (3.16). Untagged fields are not
  stored and cannot be restored.
- **Look-back returns a generic series**: a time column plus named value columns. It is not the entity struct,
  since an aggregated bucket is not an entity sample.

### 3.2 The primitives that hide `onchange` storage

Raw rows are unusable for `onchange` columns (mostly NULL), so the reader hides it and offers:

1. **As-of**: the latest value of each field at or before a time. `always` fields come from the latest row.
   `onchange` fields use one scalar subquery per column in a single statement
   (`WHERE col IS NOT NULL AND ts <= $t ORDER BY ts DESC LIMIT 1`), bounded by a maximum lookback.
   `GetMostRecentSample()` is as-of "now".
2. **Range read with carry-forward**: `onchange` fields in the range are forward-filled, seeded from the as-of
   value at the start of the range. Replay and graphs therefore see an ordinary step function.
3. **Transitions** *(proposed)*: the rows in a range where a field's value differs from the previous row's, plus
   the field's state at the start of the range. A standard SQL window query (`LAG`). It feeds the event timeline
   (3.12), and netmon's "last online/offline event" on restore (the latest transition).
   - Works for any field, for example **IP address changes**: each transition is a new labeled segment holding the
     value. Netmon's address list is stored as comma-joined text (3.16), and that text is the label.
   - Because of the hourly checkpoints (3.3), a non-NULL `onchange` value no longer means it changed. The window must
     compare each non-NULL value with the previous non-NULL value (`LAG` over the rows where the column is not
     NULL), not with the previous row.
4. **Calendar-day buckets and sums** *(proposed)*: buckets that are fixed durations or **calendar days in a named
   time zone**, with a sum aggregate. Netmon's daily totals are such a sum per local day, of the increases computed
   from consecutive rows with the shared rule (3.16). **Counter increase** from raw rows alone (no uptime) is only a
   fallback for rows written before the new columns exist; there, a step backwards cannot be told apart from a
   reset or rollover, so it is skipped and reported.

### 3.3 Checkpoint rows (decided)

The writer writes a **full row (all `onchange` columns populated) at least every hour**, per table, by skipping the
`onchange` filter when the last full row is older than the interval. This bounds the as-of scan-back to one interval,
makes any range start work, and costs a few rows an hour.

- **Interval: one hour.** Make it a dblog plugin setting with a default of one hour. **(decide)** whether a per-entity
  override in `tracking.Config` is wanted; not needed to start.
- Data written before checkpoints exist has none, so as-of keeps the scan-back with a lookback cutoff as the fallback.
- The in-memory previous args mean a restart already produces a full row; the checkpoint covers long-running processes.

### 3.4 Database seam (pmaas-plugin-dblog)

- The reader sits behind a small internal dialect interface: quote identifier, bucket expression, placeholder style.
  PostgreSQL is the only implementation. Time bucketing is the main vendor-specific part.
- The existing writer already has PostgreSQL-specific code (`information_schema`, `timestamp with time zone`, `$n`
  placeholders). It is **not** refactored as part of this work.
- The reader uses **its own connection(s)** and per-request contexts, never the writer's connection or goroutine, so
  a slow query cannot stall writes. The writer has had deadlock problems before (see the git history).
- Look-back queries need an index on `lastupdatetime`. Make table creation create it, and create it on existing
  tables too (`CREATE INDEX IF NOT EXISTS` at startup); this is the README's "mark a field as indexed" TODO.
  **(verify)** that nothing else relies on the id being the only index.

### 3.5 Restoring state in each plugin

- **Environment thermometers:** become `HistoryAwareTrackable`. On startup, **replay** the day's rows (since
  local midnight) through the entity's existing update logic. That keeps one source of truth for what counts as a
  high or low, and it recovers the time of each extreme. The thermometers poll every 5 minutes
  (`PollIntervalSeconds: 300`), so a day is about 288 rows and no aggregation is pushed to the database for this.
  Today's update logic stamps each extreme, and the day rollover, with the current time; replay needs it to take the
  sample's own time.
- **Wireless thermometers and thermostats** keep the same day extremes, so they restore the same way (verified: all three
  kinds share the update logic). The thermostat's event markers (3.15) restore with as-of.
- **Netmon host and interfaces:** not plain replay. See 3.16 for what the code does and the restore plan.

### 3.6 Entity page and renderer variants *(decided)*

- **Route: `/entity/{id}`, in core**, parallel to `renderList`: core already knows the id, the owner, the view and the
  renderers, and asks the render plugin for the page chrome the way `renderList` does. It is not a plugin route, since
  plugin routes are namespaced under the plugin's path. The handler makes the entity's view with `GetEntityViews`, finds
  the detail renderer for its type, and renders it. An unknown id is a 404.
- **Detail renderers.** Add `RegisterEntityDetailRenderer(type, factory)`, beside `RegisterEntityRenderer`, which is
  unchanged. A plugin may register a detail renderer for a type; if it does not, the entity has no page. The detail
  renderer is given `{EntityId, Name, Value}`, where `Value` is the view's value (what the list renderer gets), since
  the value alone has no PMAAS id and the charts need one. The detail template can include the list card. (This is the
  spec's earlier "variant parameter", done as a second registration so that no existing signature changes.) Media queries
  alone were rejected: the detail page needs different content (charts, a range picker, data fetching), not only a
  different layout.
- **Cards link to the page.** The title of a card links to `/entity/{id}`, only for a type that has a detail renderer
  (core knows which). Only the title is a link: a link around the whole card, or an overlay, would nest the interactive
  elements some cards have (a switch) inside it. Where the title is drawn (one wrapper or each plugin's template) is to be
  checked when it is built.
- **Order of pages:** thermometers, then thermostats, then netmon (3.13, 3.16).

### 3.7 Generic data endpoint and data sources *(decided; the signatures are proposals)*

- Endpoint: `GET /entity/{id}/data?source=<name>&from=..&to=..&maxPoints=..[&tz=..]` (`tz` in 3.17), a core route like
  the page. Core resolves the entity (its type and owning plugin) and the source, and returns 404 for an unknown entity
  or source.
- **Data sources are registered by entity type**, as renderers are: `RegisterEntityDataSource(type, name, fn)`, for
  example the thermometer's `climate` (temperature and humidity) and `signal` (RSSI and battery). A source is a function
  from a request to a table. It is not registered per entity, so there is nothing to clean up when an entity goes, and a
  source is found by the entity's type and the name.
- **The request goes to the owning plugin's goroutine, and the query does not run on it** (the actor model). Core runs the
  source's function on the plugin's goroutine (`ExecVoidFn`), where the function finds its entity by id in the plugin's own
  state and reads what the query needs (the entity's history repo) without any locking. It only reads that, starts a worker
  goroutine that the plugin tracks (so a stop cancels and waits for it), and returns at once, so the plugin goroutine is never
  held by a query. The worker calls the history repo and builds the table. Shape (built):
  `func(entityId string, request DataRequest) <-chan DataResult`, where `DataResult` is `{Response, Err}`. (An earlier version of
  this text gave the function the entity itself. Core cannot: its `InvokeOnEntity` is disabled, and the entity a plugin
  registers is not always the one it keeps its state in, so the plugin looks it up.) The function
  returns a **result channel**: capacity 1, one result sent, never blocked on. Core selects on the channel and the
  request's context, so a browser that goes away cancels its query (the request carries the context, which the worker
  passes to the repo), and the worker's late result is dropped into the buffer and collected. A channel closed with no
  result is an internal error (500) at once, not a wait for the time limit.
- **An SPI helper builds the channel** so that a plugin writes only the query:
  `StartDataQuery(ctx, workers, query func(ctx) (DataResponse, error)) <-chan DataResult`. It makes the buffered channel,
  starts the worker in the plugin's wait group (so a stop waits for it), sends the one result, and **recovers a panic in
  the query into an error result**. That last part matters: a panic in a worker goroutine is not caught by the mailbox and
  would end the whole process, not only the plugin's loop. `spi.Values` makes a column's values from numbers, NaN being a gap.
- The **renderer's template says what each chart needs** (source, series, axis, style), for example as `data-*`
  attributes. A script reads them and fetches the data. Switching the range is just another fetch.
- Granularity: the client sends a range and a target point count; the source chooses the bucket size
  (rules in 3.11).
- Response: **columnar** JSON, a time column plus named value columns with units, nulls for gaps (a source can
  instead return events, 3.12). Timestamps are
  UTC epoch; the response also names the zone the server used (`timeZone`), and the chart draws its axes in it (3.17).
- Safeguards: cap the range, enforce a minimum bucket, and cap the row count, so a bad URL cannot make the
  database scan a year of rows. GET only, read only. A query waits for a place in the read pool (3.10) within the
  request's time limit.
- Errors: 404 for an unknown entity or source, 400 for a range or point count out of bounds (`ErrTooManyRows`), 503
  if the plugin is stopping, 504 if the time limit passes, 500 for a query that failed or panicked, or a channel closed with no result. A missing history repo (dblog absent or late) is not an
  error: the table is empty, and the page shows no graph.
- **Verified:** the history repo is safe to call from any goroutine and may block on I/O (the `TrackableHistoryRepo`
  contract), which is why the worker, not the plugin goroutine, calls it.

The flow of one request:

```mermaid
sequenceDiagram
    autonumber
    participant B as Browser (chart script)
    participant C as Core (/entity/{id}/data)
    participant P as Owning plugin goroutine
    participant W as Worker goroutine (tracked by the plugin)
    participant R as History repo (dblog reader)
    participant D as PostgreSQL

    B->>C: GET /entity/{id}/data?source=climate&from&to&maxPoints&tz
    C->>C: look up the entity (type, owner), the source by type and name, check the caps
    alt unknown entity or source, or out of bounds
        C-->>B: 404 or 400
    end
    C->>P: ask: run the source with the entity id (a closure on the plugin's mailbox)
    Note over P: Runs on the plugin goroutine. Finds the entity by id,<br/>reads its repo handle, starts the worker, returns the channel.
    P->>W: StartDataQuery: start the tracked worker with the request's context
    P-->>C: the result channel (capacity 1), the plugin goroutine is free
    W->>R: Range(table, fields, from, to, bucket)
    R->>R: wait for a place in the read pool
    R->>D: bucketed SELECT
    D-->>R: rows
    R-->>W: series
    W->>W: build the columnar table (nulls for empty buckets)
    W-->>C: one DataResult on the channel (buffered, never blocks)
    C-->>B: 200, columnar JSON (UTC epoch)
    Note over B,C: If the browser goes away, the request's context is canceled,<br/>the worker's query is canceled, and its result is dropped.
    Note over P,W: If the plugin stops, its tracked workers are canceled and waited for.<br/>A panic in the query becomes an error result, not a crash.
```

**Built for step 4 (not yet released):**
- **SPI:** `EntityRoutePrefix`, `EntityPath(id)` and `EntityDataPath(id, source)` (the id is escaped, see below), `EntityDetail`,
  `DataRequest` (with a `Context`, the checked range, `MaxPoints` and the `Location`), `DataColumn`, `DataResponse` (epoch
  seconds, columns of `*float64`), `DataResult`, `ErrDataBadRequest` and `ErrDataNotFound`, `EntityDataSourceFunc`,
  `StartDataQuery`, `RegisterEntityDetailRenderer`, `GetEntityDetailRenderer`, `RegisterEntityDataSource`,
  `RenderDetailOptions`, and `RenderDetail` on `IPMAASRenderPlugin`.
- **Core:** the two routes (`entitypage.go`), the registrations on the plugin wrapper, and the checks of a data request: the
  range defaults to the last day and is at most 400 days, `maxPoints` defaults to 500 and is from 2 to 5000, `from` and `to`
  are epoch seconds or RFC 3339, `tz` is an IANA name, and a request takes at most 30 seconds. Failures answer with a
  generic message; the text of the failure is logged.
- **Entity ids contain slashes** (an id begins with the path of the plugin's package), so a link has to escape them: the router
  matches `%2F` as part of one segment and gives the handler the id as it was, and a raw slash is a 404. `EntityPath` does it.
  A reverse proxy that decodes `%2F` before it forwards would break the links; none is known to be in use.
- **A detail renderer is found like a list renderer,** by the type a view value points to (a renderer is registered for a struct,
  and the view holds a pointer to one), which is why the lookup in core and in `basicwebui` dereferences it.
- **`basicwebui`:** `RenderDetail`, with a template of its own, `detail_layout`, which calls the shared layout. It must not be called
  "layout": the template engine finds a template's entry point by name and caches it by name, so a second template with the
  list's name would have been served the list's page. The page is made whole before anything is written, so a failing
  renderer gives an error page and not half of a page.
- **The environment plugin:** the `climate` data source (temperature, and humidity if any reading has it) for both hosted kinds,
  registered by type; detail renderers for both, which draw the card and then what the page adds (so far a link to the data as
  JSON: the chart is step 5); and the card's title links to the page when `HasDetailPage` is set, which it is for the entities
  the plugin hosts and not for copies mirrored from another node. The entity keeps the history repo it is given (even when
  it does not restore from it) so that the source can reach it. The source returns the stored rows when they are no more than
  `maxPoints`, and otherwise average buckets (the smallest step of 1m, 5m, 15m, 1h, 6h or 1d that fits, by calendar day in the
  requested zone for a day, and fixed 24 hour buckets when the zone is the server's, which has no name a database can use).
  The plugin's `Stop` cancels the queries that are running and waits for them, and a query is not started once it has begun.
- **Not done:** the thermostat's own sources (setpoints and the state strip), and a data source for netmon.

**Built for step 5 (the thermometer chart).** `basicwebui` has `js/chart.js` and `css/chart.css`, which the detail template
sends. A page asks for a chart with an element `<div class="pmaas-chart" data-url=".." data-default-range="24h"
data-series='[..]'>`, where each series names a column of the source, a label, a color, and an axis (`left` or `right`).
The charts of a page share one set of controls and one window (a `ChartGroup`): moving the window, choosing a range or a unit changes
every chart together, and the refresh is set once all of them have answered. The script draws each with uPlot, has plain links for 24 hours, 7 days and 30 days, for the period before and after, and for now (one that is not available, such as next from now or the range in use, stays as text and is not a link),
and refreshes a window that ends now at an interval that depends on the range (a minute on 24 hours, 5 minutes on 7 days, an hour on 30 days; not while the page is hidden). The detail page is marked
`data-no-reload`, which `page.js` honors, so the idle reload does not throw the chart away. The environment plugin's
thermometer page declares temperature (left, blue) and humidity (right, orange). A series that says `convert: temperature` is
Celsius from the server, and the chart has a °C / °F pair of links (Celsius until the browser chooses, kept in its storage); the
endpoint always sends Celsius. Every scale gets five equal, round steps and every axis has a tick on each, so the right axis's
ticks land on the left axis's grid lines (uPlot's per-axis `splits` and a scale `range` function).

A wireless thermometer's page has a second chart, of the battery level (left, blue, %) and the signal strength (right, orange, dBm),
from a second source, `signal`, which is registered for wireless thermometers only: a thermostat has no battery or radio. The
sources share one query (raw rows, then buckets when they would be too many) and differ in the columns they name; a column that
no row has a value for is left out. The script is plain ES5 like `page.js`, and its logic is
tested in node (`js_test/chart_test.js`). uPlot's own drawing was not run in a browser by the tests.

**The detail page of a thermometer (full width, no card for a wireless one; the browser's navigation replaces a Back link).** Besides
the charts, which share one set of controls (window, previous/next, unit), the page shows numbers. They come from four more sources,
each answering in the data endpoint's shape: a block of numbers is one row, with a column for each (the row's time is the end of the
range), and the table of days is a row for each day. Nothing needs an extension of a producer interface.

- `current`: the entity's live state, read on the plugin goroutine from `Thermometer.Live()` (wireless adds battery and RSSI), with
  no query: the reading and when it was taken, the dew point (Magnus formula, b 17.62, c 243.12; none without a humidity above
  zero), and today's high and low of temperature and humidity with their times. A thing the entity does not have has no column. The
  page asks again every 30 seconds, not while the page is hidden.
- `period`: the high, low and average of the chosen window. One bucketed query (hours; days when the window is over 40 days) of Min,
  Max, Avg and Count of temperature, humidity and (wireless) RSSI. The extremes are those of the buckets, the average is weighted by
  each bucket's count, and the time of each temperature or humidity extreme is found with a raw query of just its bucket (the start
  of the bucket if that fails).
- `daily`: a row for each calendar day of the window (in the server's zone, or fixed 24 hours without a named zone) with the low,
  average and high of temperature and humidity. The page shows it newest first.
- `battery` (wireless only): the last level of each day of the last 400 days (one bucketed query, so a level that wobbles all day is
  one point a day, and the answer is at most about 400 points whatever the wobble). The level, when it was last renewed (the last
  time the level rose by ten points or more from one day to the next; a smaller rise is a wobble), the drain (a least-squares line
  through the last 45 days since then, needing at least four days over a week, and a falling line), and the time left, which comes from
  the discharge curve (3.13) and not from the drain. A battery older than the 400 days has a level and a drain and no renewal date.
  Refreshed hourly; the page says "estimated".

In the page, the numbers are elements with `data-stat` (a column) and `data-format`; a block whose stats have no value is hidden. The
panels of the window (`period`, `daily`) are loaded with the charts; the live ones (`data-refresh`) load themselves. The unit links
convert the temperatures of the panels as well as the charts.

### 3.8 Graphs (front end)

- Line and filled-under-line series; **left and right Y axes** so temperature and humidity share a graph.
- Hovering shows the exact value, with a visible indicator on the hovered point.
- **Decided: uPlot 1.6.32 (MIT), vendored** in the web UI plugin's static content (`static/uplot`, with its license and a
  SOURCE record of where the files came from), loaded by the detail template before the chart script. It was loaded from a
  public CDN first, to see whether it suited; it does, and an old iPad (iOS 9) could not load it from the CDN, so the page now
  serves it. A browser that cannot run it gets a message in place of the chart, and a chart that fails while drawing says so
  with the browser's own message. Original recommendation: uPlot: small, no dependencies, native
  time axes, dual axes, and aligned-column data that matches the endpoint's response. The tooltip is a small amount of our
  own code. Chart.js is the alternative: easier tooltips, but larger and it needs a date adapter. **(verify)** the
  current version and license when vendoring, and keep the license file with the vendored files.
- Gaps (nulls) are not connected across.

### 3.9 Restore lifecycle *(decided; the numbers are proposals)*

- **Not in the plugin's `Start`.** The history repo does not exist yet at that point: dblog hands it over later with
  `SetHistoryRepo`, when it sees the entity registered (by event, or by its startup scan). Nothing guarantees dblog is
  ready when the entity's plugin starts, and blocking `Start` on a database would let a dead database delay the whole
  server.
- **Trigger: `SetHistoryRepo`.** It runs on the entity's plugin goroutine, so it must not query inline. It starts a
  goroutine that is tracked (so `Stop` can wait) and has a cancellable context. That goroutine runs the query, then
  enqueues the apply on the plugin goroutine. Netmon's `Host` already has this shape.
- **Once per entity per process.** A later `SetHistoryRepo` (dblog re-registering the entity) does not restore again,
  because live state is newer than the database.
- **Uniform rule *(decided)*: restore always runs before live tracking starts.** No merging, for every entity. Until
  the restore finishes, live updates are held, not dropped: the thermometers buffer the updates they receive and
  apply them in order after the restore; netmon's first poll waits. The restore replaces the entity's state, then
  the held updates are applied on top.
  - The wait ends as soon as the restore completes, or fails (database down: go live immediately), or a bounded
    time runs out (default about 10 seconds, a setting), measured from the entity's start. A restore that arrives
    after the time ran out is discarded with a warning.
  - **The gate exists only when a restore can happen** *(decided; implemented)*. There is no gate, so no wait, when:
    the entity is not `HistoryAwareTrackable` (or its plugin has no history support); its tracking is off
    (`TrackingMode` 0, for example the unnamed devices, which dblog never tracks and never hands a repo); or no
    history provider is configured. The entity knows the first two itself. For the third, core says whether a
    history provider is declared: the provider plugin calls `container.DeclareHistoryProvider()` in `Init`, and an
    entity plugin asks `container.HistoryProviderDeclared()` when it registers its entities, which is after every
    plugin's `Init` has run, so the answer is final by then.
  - **A plugin must not rely on a start delay.** Registering an entity does not hand it a repo at once: dblog sees the
    registration event on its own goroutine and calls `SetHistoryRepo` some time later, which can be after the
    plugin's first scan if the plugin has no start delay (netmon happens to have a 10 to 55 second one, but nothing
    requires a plugin to). So an entity that can be given a repo calls `Expect()` on its
    `tracking.RestoreCoordinator` when it registers, if a provider is declared. Live tracking then waits for the repo
    to arrive and the restore to finish, up to the bounded time, whenever it starts. An entity that never expects
    (no provider declared) is not held back.
  - The wait ends as soon as the restore completes or fails, or the provider says there will be no repo: dblog calls
    `SetHistoryRepo(nil)` for a history-aware entity it will not serve (no reader, no time field, a bad schema), and a
    plugin does the same for an entity whose registration failed. The bounded time is a backstop for a provider that
    never answers, for example one that is slow to start: a repo that arrives after live tracking started is not
    restored from.
  - **No separate lifecycle phase is needed.** A phase after `Start` ("all plugins started, now begin tracking") would
    make the arrival time deterministic, but it would give every plugin a new callback to implement and would need core
    to know when the asynchronous event dispatch had drained. Expect, decline and the timeout give the same guarantee
    for the entities that ask for it, without touching the plugins that do not. Reconsider if a plugin needs something
    else to be settled at start, not just history.
  - Implement the gate once, as a small helper in `pmaas-spi/tracking`: a channel that is closed when the restore
    ends, with a wait that has a timeout. Closing never blocks and any number of waiters can use it, which also
    removes the hazard below.
- **Known hazard in netmon's current gating, to fix with the read path.** `Host.signalLoadDone` sends on an
  unbuffered channel and nothing is guaranteed to receive: if `WaitForInitialLoad` ran before `SetHistoryRepo` created
  the channel, it returned immediately and nobody receives, so once a restore actually succeeds the send would block
  the plugin goroutine. It also writes `loadStateDone` from another goroutine (a data race). It has not mattered,
  because `GetMostRecentSample()` always fails today. **(verify)** by test when implementing; not run so far.

### 3.10 Read concurrency *(proposed)*

- A **dedicated read pool** (`database/sql` pools connections), separate from the writer's connection.
- Proposed defaults, as settings: at most 4 connections; restores limited to 2 of them, so a startup burst cannot
  starve graph requests; a timeout on every query.
- At a few dozen entities and tens of milliseconds per restore even one connection would cope. The pool is headroom.
- A restore query's timeout must be shorter than the restore gate's bounded time (3.9), or a restore could finish only
  to be discarded. The exception to "tens of milliseconds" is netmon's month of daily totals (section 6).

### 3.11 Downsampling: uniform buckets, no interpolation *(decided)*

- When a range holds more rows than the client asked for, the provider returns a **bucketed series on a uniform
  grid**, computed by the database. **Nothing is interpolated**: an interpolated value is invented, and across an
  outage it would draw a line through a period where nothing was measured.
- **Bucket size** is the larger of the entity's poll interval and range divided by the target point count, rounded to a
  nice step (1m, 5m, 15m, 1h, 6h, 1d). Buckets align to a fixed origin, so they do not shift as time moves. Sub-day
  buckets are fixed width; day-sized buckets are calendar days in a named time zone (3.17, 3.2 item 4), which handles
  DST.
- **Aggregate by kind of field:** gauges (temperature, humidity, RSSI) average, and may also return min and max so a
  graph can show a band that does not hide spikes; stateful fields (battery, status) take the last value; counters
  (netmon bytes) become rates using the shared reset rule (3.16), computed by the netmon provider.
- An **empty bucket is null**, and the chart breaks the line there, unless the entity sets a **carry-forward limit**
  (`tracking.Config.CarryForwardLimit`, set by the producer's registration, zero by default): an entity that writes a
  row only when something changes (push, 3.13) has rows further apart than a fine bucket, so a quiet stretch has empty
  buckets that are not stretches without data. A bucket with no row then takes the previous value of each column when
  the newest row that has a value is no older than the limit at the start of the bucket, and is null after that. A
  count or a sum is never carried. The previous value is looked up before the range too, so a view that starts in a
  quiet stretch is not blank at its left edge. What is carried is the previous bucket's aggregate (its average, for a
  gauge), not the last row.
- When the range holds no more rows than the target, return **the stored rows as they are**, with their real
  timestamps. The chart library places each point on the time axis by its timestamp, so a non-uniform spacing needs
  nothing special.
- **Which timestamp.** A row's only time is the entity's own `LastUpdateTime`: the sample time for the thermometers
  and the poll time for netmon (3.16); there is no separate insert time **(verify)**. The poll loop is a steady
  ticker (thermometers 300 s, netmon 60 s), but the x-values need not be
  evenly spaced: a sensor that advertises more often than it is polled gives jittered times, and a silent sensor
  gives repeated rows with an unchanged `LastUpdateTime` (3.14: dblog keeps writing a row each poll). The reader
  collapses such repeats, and a repeated `LastUpdateTime` is the signal for the "no data" state in the event
  timeline (3.12). A gap longer than twice the poll interval is the same signal (PMAAS or the database was down).
- PMAAS downtime and database outages leave real gaps; a long outage with queued writes still stores rows with their
  original sample times.

### 3.12 Event timeline *(proposed)*

Outages are intervals, not instants, so a line graph is the weakest way to show them. Support, in this order:
1. **State strip:** a thin horizontal bar under the main chart, coloured by state (up, down, no data), sharing the
   chart's time axis and cursor.
2. **Shaded bands** behind a line chart (for example RTT with the outage windows tinted).
3. **Tick markers** for instantaneous events, with tooltips.

The data endpoint returns a second kind of response, `events`: records of `{start, end, state, label}`, built from the
Transitions primitive (3.2). Periods with no rows, such as when PMAAS itself was down, are shown as "no data", never as
"down". **(verify)** that uPlot can do the strip; I believe it has a discrete-timeline demo, which was not checked.

### 3.13 Thermostats: heating and cooling *(proposed, for the thermometer phase)*

- What is tracked today (the environment plugin's `ThermostatData`): `HvacStatus` (`OFF`, `HEATING`, `COOLING`),
  `Mode`, `EcoMode`, `Temperature`, `Humidity` and `Connectivity`, all `always`; and the heat and cool setpoints,
  `onchange` and null when the mode doesn't use them. They poll every 300 s (`buildTrackingConfig` is shared by every
  re-hosted entity kind).
- **Graph:** the temperature line, the setpoints as step lines (the carry-forward in 3.2 gives these directly), and a
  state strip for `HvacStatus` (heating, cooling, off) built from Transitions. Time when the thermostat is offline
  (`Connectivity`) or silent is "no data", never "off".
- **Totals:** the detail page shows total time heating and total time cooling over a chosen period (day and week
  offered; exact choices TBD). The provider derives them from the `HvacStatus` intervals, clipped to the range and
  summed in Go (a few rows a day), so no new SQL primitive is needed. Show coverage with the figures, for example
  "heating 3 h 12 m, cooling 0 m, of 22 h observed", since no-data periods are excluded.
- **Accuracy:** `HvacStatus` is sampled every 5 minutes, so each cycle edge is uncertain by up to 5 minutes and a
  cycle shorter than that can be missed; totals are estimates. Two ways to tighten it, cheapest first:
  1. A shorter poll interval for thermostats (`buildTrackingConfig` would take the interval; 60 s is about 525,000
     rows a year).
  2. Log on change: implement push tracking in dblog (`ModePush` exists in the SPI, and dblog has a TODO for it),
     so each status change is a row with its own time. **(verify)** that the Nest plugin delivers status changes as
     they happen and not only on its own polling.
  **Decided (Nest thermostats): log on change (option 2).** The Nest plugin receives its updates by cloud pubsub, so
  they are pushed. Notes from reading the code: dblog ignored `ModePush` (a TODO), and the stub the Nest plugin hands
  out is not a `Trackable`, so the Nest entity itself was never tracked: only the environment plugin's re-hosted
  thermostat is recorded, polled every 5 minutes. A pubsub message, or a poll (every poll interval, up to an hour),
  is applied to the Nest entity with Google's timestamp or the poll time. `lww.Register.Set` accepts any value whose
  timestamp is newer, whether or not the value changed, so **every message and every poll is broadcast** as a state
  change, one event each, and the entity's `LastUpdateTime` means "last heard", not "last changed". (An earlier note
  here said Nest drops unchanged messages before broadcasting; that was wrong.) The decisions:
  - **Only the re-hosted entity records.** It has the restore, the `HvacStatusSince` marker and the page. The Nest
    entity's own tracking config is explicitly empty, so a device is not logged twice if its stub ever becomes
    trackable.
  - **The producer hints the mode** *(done, not yet released)*. The re-hosted entity's tracking config is built when it
    registers, from a hint the producer's stub gives: the optional `environment.ITrackingModeHint`, whose
    `TrackingMode()` returns `tracking.ModePush` or `ModePoll`. It is metadata about how updates arrive, not part of
    the state. Without it, the default is polling every 5 minutes. The Nest stub says push; the Bluetooth thermometers
    can opt in later. It applies to wireless thermometers as well as thermostats.
  - **Debounce in dblog** *(done, not yet released)*. The entity only signals that its tracked data changed; the
    push loop of dblog's poller task coalesces the signals per entity, with a trailing window (default 2 seconds) and a
    maximum wait (default 10 seconds) so a steady stream cannot hold a row back for ever. Both are settings of the
    dblog plugin (`PushDebounce`, `PushMaxWait`) and can be overridden per entity in its tracking config. The row is a
    snapshot of the whole state when it is written, so messages that arrive close together become one row. Its time is
    the entity's own update time (Google's timestamp), so the debounce delays the write and not the recorded time of an
    edge. A first row is written soon after tracking starts, since what an entity signaled before that is gone; an
    entity with no data yet (still restoring) is skipped, and signals when it has some.
  - **The signal is a handle dblog hands to the entity**, as it hands the history repo: payload-free, thread-safe and
    never blocking (a "something changed" flag, not a closure into dblog's state). It is not sent over the event bus,
    which routes through the single global dispatch goroutine and needs a new event type, since none of the existing
    events covers a change of the tracked data. The entity signals only after it is live, so nothing is signaled while
    its updates are held for the restore. The cost is a new optional interface on the entity, and a rule that the
    signal must stay non-blocking. The event bus remains the alternative if that rule proves hard to keep.
  - **Every debounced change is a row at first.** Temperature and humidity arrive on the same stream and probably change
    far more often than the HVAC state does. A cap for sensor-only changes (for example at most one row in 5 minutes,
    with state, setpoint, mode and connectivity changes written at once) is held back until the data shows it is
    needed. It would be declared with a field option in the `track` tag, and dblog would compare the last written
    values of those fields.
  - **The checkpoint still applies**: the writer writes a full row at least once an hour.
  - **A gap in the rows no longer means "no data".** With rows written on change, readers treat them as a step
    function: a row holds until the next one. "No data" comes from the run record (a restart or crash ends the
    knowledge) and from connectivity, which is itself logged when it changes. The state strip and the totals must be
    built that way.
  - **Quiet buckets** *(done)*. A push-tracked entity carries its values forward for up to 75 minutes
    (`CarryForwardLimit`, 3.11): the Nest plugin polls once an hour, so a row comes at least that often while the
    connection works, and the 15 minutes beyond is slack for a late poll. A bucketed range then shows the value it had across a quiet stretch, and a gap
    only after more than that much silence. Measured on the thermostats: since push tracking began, rows are 30 to 60
    minutes apart overnight, so most 5 and 15 minute buckets are empty (67 of 85 five-minute buckets on one
    thermostat), while no hourly bucket is, which is why a view of a few days broke and a week did not. Silence longer
    than the limit is a real gap, such as the Google token that expired and left five days with no rows while the
    server ran, and that no run record could show. The rule needs nothing but the rows, which matters because the
    run record only covers the time since it was added. A first version carried values only while the run record said
    the server was running, and left the earlier history in fragments. A polled entity has no limit unless its
    registration sets one: its rows are at a steady interval. Raw rows (the range fits the requested points)
    are not touched: the chart joins them with a straight line, which for a step function is a slight
    misrepresentation, tolerated for now.
  - **No heartbeat** *(decided)*. A row at least every 5 minutes was considered, to keep gaps meaningful, and dropped.
    A row stamped with the time it was written says that PMAAS held the state, not that the device was heard, so it
    would keep rows flowing while the stream was silent, which hides the gap it was meant to reveal; a row with the
    entity's own time repeats the time, and the reader drops rows with the same time as the one before. The Nest poll
    already produces an update, so a row, at least once per poll interval. `UpdateCount`, connectivity and the run
    record say what a gap means. Revisit with the measured update rate: a shorter Nest poll interval is the simplest
    way to bound a gap.
  - **To measure the rate first,** the thermostat row carries `UpdateCount`: the number of state updates the entity
    has applied since the process started, counting the one that seeded it at registration. It is ever increasing, not
    restored, and starts again at every restart; the difference between two rows is the number of updates the later
    row covers. It is written with the rows (done, not yet released). It counts the updates the environment plugin
    receives, which for Nest is every pubsub message and every poll, changed or not.

**Built for the thermostat page** *(not yet released)*. The page is the thermometer's (3.7) plus:

- **Setpoints on the chart.** The thermostat's `climate` source adds `heat_setpoint` and `cool_setpoint`: dashed step lines (red and
  teal) on the temperature's scale, in the chosen unit. They are stored on change, so a bucket answers with its last value. A mode
  that does not use a setpoint has none, and **a setpoint of zero is a gap**: zero means the producer has not reported it (as after a
  restart, or in eco mode, when the device reports none). The writer now stores NULL for it, and the source treats the zeros already
  stored the same way.
- **Now:** what the system is doing and since when, the setpoints, and the connection and since when (from `Thermostat.Live()`).
- **A strip** of what the HVAC did over the window (`state` source): a row for each stretch, with its start, its end and its state
  (0 off, 1 heating, 2 cooling, empty for no data), drawn as colored divs as wide as their share of the window, with a title on each.
  It is not a uPlot chart, so it works in old browsers; its margins match the chart's axes, so it sits under the plot.
- **Totals** (`runtime` source): heating, cooling and off time of the window, and the time observed, which the page shows as "observed
  of range".
- **Eco mode** (`eco` source): a second strip under the HVAC's, with a thin line between them, of when eco mode was on. Its rows are
  those of the `state` source (start, end, state, 0 not eco, 1 eco, empty for no data), built the same way from the `EcoMode`
  transitions: `OFF` is not eco, any other mode is eco (`MANUAL_ECO` is the one seen), and a blank one is not known. The strip
  names its own states (`data-states` and `data-names` on its element), and the legend has a key for eco. A thermostat in eco
  reports no setpoint, which is why the setpoint lines have gaps then.
- **What "observed" leaves out.** The strips and the totals come from one timeline: the transitions of the field in the window, each
  state held until the next, cut to the time in which the status is known and the thermostat was not offline (the `Connectivity`
  transitions). The status is known from each row of the history, for as long as the carry-forward limit (3.11, 75 minutes) after it,
  and from the newest row before the window into it. Anything else is no data: before the first known status, a silence longer than
  that, an offline thermostat. A silence is the server not running or the connection lost, as when the Google token expired; the rows
  are all it needs. It replaces the first version, which cut the timeline to the run record, and so showed no data for everything
  before the run record began. A range with more than 5000 changes of the field, or 20000 rows, is refused.
- **The two entity types cannot be told apart by the core.** `entities.WirelessThermometer` and `entities.Thermostat` are interfaces
  with the same methods, so each is assignable to the other, and the core takes the first registration of a source name that an
  entity's type fits. Every source is therefore registered under both types, and finds the kind of the entity it is asked about
  (a type switch on the hosted entity) and answers for that kind, or says there is no such source. (Registering a source for one type
  gave a thermostat the wireless thermometer's: a period query for RSSI, which a thermostat does not have, and no setpoints.)
- **The battery level** is that of the newest sample, and the days before it are the last level of each day for 400 days. The first
  version read the changes of the last 120 days, up to 2000, and gave only the level when the list was cut off. A thermometer whose
  level wobbles between two values (Master Bedroom changed 5570 times in 120 days, 1527 in the last 30) always cut it off, and one
  renewed 199 days ago was outside the 120. A level a day is independent of the wobble, and smooths the line the drain is found from.
- **The time left is read off a discharge curve, not extrapolated.** The alkaline cells drain slowly at first and faster as they empty
  (0.3 percent a day from 90 to 70, 0.7 at 50, 1.8 at 20), so a line through the recent levels says far too long: tested on each
  battery that ran down (leave one out, the curve from the others) it was out by 100 days at 80 percent, 145 at 60, 36 at 40 and 14
  at 20, always too long, against 19, 14, 5 and 2 for the curve. `batteryCurve` in `battery.go` has the days to reach each level, and
  the days left from it, every five percent, interpolated: the medians of the seven batteries that ran from full to empty (184 to 283
  days, median 212; one was Patio, outdoors) and of the days left from each level of a few more that ran part of it.
  `scripts/batterycurve.py` finds it again from the database as more batteries finish, and with `--backtest` tests it, leaving each
  battery out of the curve that predicts it. The estimates are derived data and are not stored: any estimate of the past can be
  rebuilt from the stored levels, so a change to the estimator is checked against the history at any time. Scaling the curve by how fast the battery has
  run so far was tried and was worse at high levels, so is not done.
- **A battery that is not draining like the curve says it is** has no time left, only a note (the `battery_no_estimate` column, whose value is the reason; the page words it, and the same note says there is not enough history when there are no days to estimate from, so the page never shows an empty block where an estimate would be): when its age (since the renewal, or
  since the start of a history that begins at 95 percent or more) is over 1.5 times what the curve has for its level, plus 30 days.
  That is lithium, or a rechargeable, which hold a level for months and then fall. A battery that drains faster is not flagged, as
  cold does that to any cell: Patio, outdoors, is at 58 percent after 91 days in the winter, where the curve has 147, and its
  estimate is only pessimistic. Its one finished battery (214 days) was ahead of the curve in the winter and on it by the end. The
  battery type is not configured; when it is, the curve could be by type, and the data to compare them is in the history.
- **Accuracy** is that of the rows: with push tracking (3.13), a change is recorded with its own time. Before that, rows were every five
  minutes, and the totals of those days are estimates good to that.

### 3.14 Writing rows: keep one row per poll *(decided)*

- Today dblog inserts a row on every tick when `LastUpdateTime` is non-zero, even if nothing changed, so a silent
  sensor writes the same stale sample indefinitely.
- **Decision: keep the current behavior**, one row per poll. Skipping an insert when the sample is identical to the
  last one written (every field equal, reusing the writer's `onchange` comparison) was considered and not adopted.
- Skipping on `LastUpdateTime` alone would not have been safe in general: for the thermometers it is the reading time,
  so other fields could change without it. For the thermostats it is already an aggregate (3.15).
- For skipping (not adopted): fewer duplicate rows, and a silent source becomes a gap instead of a flat line of stale
  values.
- Why keeping every row won: a row per poll is a heartbeat showing PMAAS was running and polling, and it is simpler.
  Time-in-state totals (3.13) come from transitions, not row counts, so they do not depend on it.
- Checkpoints (3.3) are unaffected: every poll writes a row, and the first one more than an hour after the last full
  row is a full row. The reader still collapses repeated rows (3.11).

### 3.15 Aggregate and event timestamps *(proposed)*

- **`LastUpdateTime` is a freshness time**: when the entity last heard anything about its device. The Nest thermostat
  entity already computes it as the latest of its per-field last-write-wins times, which include `HvacStatus`, the
  setpoints and `Connectivity`, and the environment plugin's re-hosted thermostat takes that value as its reading time.
  So, as the code reads today, a status or setpoint report does advance it, and it is not a defect for the thermostats.
  It also advances on a poll that reports unchanged values (the Nest entity's comment on `OfflineSince` says as much),
  so it means "last heard", not "last changed". Netmon's is the poll time (3.16).
- **Event timestamps are separate markers**: the exact time of the latest transition, set only when the state really
  changes. The Nest entity already has `OfflineSince` and `OnlineSince` and keeps them out of the freshness
  aggregate on purpose. Add the same for the HVAC state (for example `HvacStatusSince`) and for netmon's up and down
  events.
- What they give: "heating since 14:32" on the page, the markers restored after a restart, and exact edges for a heating
  cycle that spans polls when the marker is stored in the row. They do not recover a cycle that starts and ends between
  two polls; only logging on change (3.13) does.
- They complement Transitions (3.2): the database derives history at poll resolution, and the marker carries the
  producer's own exact time of the latest change.
- **New columns on existing tables:** dblog's writer already adds missing columns to an existing table (the README's
  "diff of table definition vs actual tables" TODO was out of date). Found while implementing step 1: it declared the
  new column `NOT NULL` when the field was not nullable, which fails on a table that has rows, so added columns are now
  always nullable. Rows from before the column existed read back as NULL, which the readers treat as unknown.

### 3.16 Netmon: what the code does, and the restore plan *(read from the code; decided)*

**Host** (`internal/host/host.go`, `data/hostData.go`)
- Stored on every poll (60 s), all `always`: `LastUpdateTime`, `UptimeSeconds`, `PingPacketLoss`, the four ping RTT
  figures and `Reachability`.
- Kept in memory only: `LastReachabilityChangeTime`, `UnreachableStartCount`, `LastUnreachableStartTime`,
  `PingUnreachableStartCount`, `LastPingUnreachableStartTime`, `LastPingReachableStartTime`,
  `LastPingPartialPacketLossTime`, `SnmpStatus`, `PingStatus` and `PingPacketsSent`. The counts mean "since this
  process started".
- **Why restore matters beyond the display.** After a restart `Reachability` starts at unknown and `PingPacketLoss` at
  0, so the first poll looks like a state change. It emits a reachability-change event, stamps
  `LastReachabilityChangeTime` with the restart time and, for a host that is down, counts a new unreachable start
  stamped with the restart time. Restoring the last stored values removes those false transitions, and a change that
  really happened while PMAAS was down is then reported as a real one by the first poll. **(verify)** what listens to
  those events (alerts, automations).
- Plan: as-of for `LastUpdateTime`, `UptimeSeconds`, `PingPacketLoss`, the RTTs and `Reachability`. `SnmpStatus` and
  `PingStatus` are refreshed by the first poll and not restored.
- **Event markers**, two options:
  - **A.** Derive them from the stored rows with Transitions: the last `Reachability` change, and the last transition
    into unreachable. The ping markers need a state derived from a threshold (loss at 100 against below it, partial
    loss in between), which Transitions does not do yet.
  - **B.** Store the markers as new `onchange` columns and restore them with as-of. It needs the column migration
    (3.15), and the old rows have no markers, so they start empty until the next transition unless A fills them once.
  - **Decided: B** for the markers the page shows, with A as the fallback when a stored marker is empty.
- **Counts** *(decided)*: they keep meaning "since process start" and are not restored.

**Interface** (`internal/netinterface/netinterface.go`, `data/netInterfaceData.go`)
- Stored on every poll: `Index`, `Name`, `Status`, `PhysAddress`, `IpV4Addresses` and `IpAddresses` (all `onchange`),
  and the byte, packet, error and discard counters and `LastUpdateTime` (`always`). The address lists are stored joined
  with commas, NULL when empty, so restore can split them again.
- `LastUpdateTime` is the **poll time** (`time.Now()`, set only after a successful poll), not a device time.
- Kept in memory only: `LastIpV4AddressChangeTime` and `LastIpAddressesChangeTime`; the rate history
  (`BytesInRateHistory`, `BytesOutRateHistory`, `CurrentHistoryIndex`: a ring of 64, one slot per poll, each the
  increase divided by the elapsed seconds); and the daily totals (`DailyBytesIn/Out`, `CurrentDayIndex`: a ring of 64
  days of which the page uses the current month, in local calendar days, with an interval that crosses midnight split
  linearly).
- Plan:
  - as-of for the stored fields, with the counters and `LastUpdateTime` as the baseline for the first poll;
  - address change times from stored markers (option B above), with Transitions on the address columns as the
    fallback (exact, since the live code stamps the poll time);
  - rate history: read the last 64 distinct samples (the reader collapses repeated rows, 3.11, so this can take more
    than 64 rows); for each, the increase from the shared rule on consecutive samples divided by the time since the
    previous one, filling the ring in order; a pair that spans more than twice the poll interval leaves its slots
    unknown (safeguard 3);
  - daily totals: the same increases summed per local calendar day from the 1st of the month (3.2 item 4), laid into
    the ring ending at today.
- **What to store so restore can classify counter steps** *(decided: option 1).* The live rule that turns two counter
  readings into a traffic increase depends on facts known only at poll time: the host's `UptimeSeconds` (device restart
  or counter rollover?), the counter width of the SNMP table the sample came from (32-bit ifTable or 64-bit ifXTable),
  and the interface's speed (to reject an implausible rate). The rows hold none of them. Two ways to give restore the
  same information:
  - **Option 1: store the inputs and keep traffic as raw counters, as SNMP does** *(decided)*. Add the host's uptime to
    each interface row (`always`, NULL when unknown) and the interface speed (`onchange`), which the speed check needs.
    Restore applies the same pure rule as the live code, factored out and shared. The width need not be
    stored: with the uptime continuing, a counter that goes backwards is a 32-bit rollover (an inference; a 64-bit
    counter does not wrap in practice). Because the rule runs at read time, fixing it (for example the uptime-0 problem
    below) also corrects history, which stored deltas cannot do. The month's restore either reads the month's rows
    and applies the rule in Go, or has the database sum the ordinary steps and return only the unusual pairs for Go to
    classify; decide at implementation.
  - **Option 2: store the deltas** (not adopted; described below).
- **PMAAS restart marker** *(decided: a run record).* The counts that mean "since process start" (`UnreachableStartCount`,
  `PingUnreachableStartCount`) go back to 0 whenever PMAAS restarts, so a stored history of them could not be read
  without knowing when the restarts were. This is separate from the SNMP traffic counters: a PMAAS restart does not
  touch the device's counters, and with the restored baseline the next reading continues from the last one.
  - History needs those counts less than it seems: the number of outages in any window is the number of transitions
    into unreachable (3.2 item 3), exact. So the plan is not to store the counts; the page keeps showing them as
    "since start".
  - A restart marker is still useful, to annotate timelines and to label the cause of a gap (the host table already
    separates a device that could not be polled, with `Reachability` unreachable, from PMAAS not running, with no host
    rows at all). Two forms: **(a)** a small run record written by dblog, with the start time at start and the stop
    time at a clean stop (a missing stop time means a crash), in one table for all entities; **(b)** an `onchange`
    column holding the process start time in the tables that want it, so restarts are Transitions of it.
    **Decided: (a).** The run record goes through the writer and its retry queue like any row, so it survives a
    database that is down at startup. **(verify)** whether the start time should be core's process start or dblog's own
    start; they differ by seconds.
- **Option 2, store the per-poll deltas** *(not adopted).* The live delta rule
  needs the host's `UptimeSeconds` (to tell a device restart from a counter rollover) and the counter width of the SNMP
  table the sample came from (32-bit ifTable, 64-bit ifXTable). The interface's rows hold neither, so restore could not
  reclassify a counter that goes backwards. A flag would say only that a reset happened; storing the increase the live
  rule computed (`BytesInDelta`, `BytesOutDelta`, `always`, NULL on the baseline poll or when rejected) keeps the answer
  itself. The rate is then the delta divided by the time since the previous row, and daily totals are plain sums, so
  restore needs no reset logic. New columns need the migration (3.15). Rows written before they exist have NULL
  deltas; for the month in which this ships, earlier days come from the counter-increase fallback (3.2 item 4) or are
  left out (decide when implementing). A device restart can still be read from the host's `UptimeSeconds` going
  backwards if an annotation is wanted.
- The database assigns an interval to the day it ended in, where the live code splits it across midnight: a difference
  of at most one interval's traffic per day.
- **Baseline after restore.** With the counters and `LastUpdateTime` restored, the first poll after a restart measures
  the whole downtime in one step, and the daily totals receive the traffic of that gap (the rate ring marks the gap's
  slots unknown, safeguard 3). That is what the `Update` comment intends ("the next successful poll will correctly
  account for the down period"). Without a
  restore the first poll only sets a baseline and the traffic during the downtime is lost.
- **Decided: always use the restored baseline.** A long gap is not a spike: the rate is the delta divided by the elapsed
  time, so it is the average over the gap. The spikes to guard against come from misclassified resets. Safeguards
  *(decided)*:
  1. A delta implying a rate above the interface's speed is rejected: the rate slot is left unknown and it is logged;
     the totals are unaffected. `IfData.Speed` (ifSpeed) is collected on every poll. It saturates at the 32-bit
     maximum (about 4.29 Gbps), so no check is made for an interface reporting that value.
  2. `getUptime` leaves `UptimeSeconds` at 0 when the uptime value is missing or unparsable, and still reports success.
     The live rule `uptime <= elapsed` then reads 0 as a device restart and adds the whole counter value. **(verify)**
     that this can happen; either way, treat an uptime of 0 as unknown and not as a restart when the rule is factored
     out.
  3. After a gap of more than twice the poll interval, the rate ring takes no averaged slot for the gap, since one slot
     would stand for hours on a chart of the last hour. The daily totals still receive the gap's traffic. The ring
     steps by the number of intervals the gap spans, and those slots stay empty (marked unknown, below), so the ring
     stays evenly spaced in
     time; today it steps once per update whatever the gap. This also changes the live behavior after failed polls.
     Considered and not chosen: spreading the gap's average over the slots it spans, since a long gap would fill the
     ring with one invented value. Empty slots are marked **unknown**, not left as a plain zero, so a chart can
     tell them from an idle interface. The same applies to ring slots never filled, such as the first hour after an
     interface starts being polled. Form
     *(decided)*: a parallel set of "known" flags beside each ring (for example a 64-bit mask), which leaves every
     existing reader seeing 0 as it does now. A sentinel value in the ring itself (`MaxUint64`) was considered and not
     chosen, since it would show as an enormous rate in any reader not updated at the same time. Two readers change: the
     interface template's current-rate display (a dash for an unknown slot) and `RenderGraph`, which must draw a gap.
     **(verify)** how `RenderGraph` is implemented.

**Load gating (3.9) for netmon**
- Only the host implements `SetHistoryRepo` today, and the monitoring task waits for the host once at its start. The
  interfaces are not history-aware. They are updated from the host's poll, so the first poll must wait for the restore
  of the host and of all its interfaces, through the shared gate.
- Fix `Host.signalLoadDone` in the same change (3.9).

**Decided:** the event markers are stored as new `onchange` columns (B, with A as the fallback); the counts stay "since
process start"; the restored baseline is always used; traffic stays as raw counters with the host's uptime and the
interface speed stored in the interface rows (option 1); a run record marks PMAAS restarts; the three safeguards are
adopted, with unknown slots shown by known flags. **Still open:** nothing in the netmon plan except the checks marked
**(verify)** and the items in section 6.

### 3.17 Time and time zones *(decided)*

- **Stored as UTC.** dblog creates every timestamp column as `TIMESTAMP WITH TIME ZONE`, which PostgreSQL keeps as an
  absolute instant whatever zone the written value carried. Nothing changes in storage.
- **Displayed in the server's zone** *(decided)*. The chart script does not send a zone. The endpoint uses the server's
  and says which in the response (`timeZone`), and the chart draws its axes in that zone with uPlot's `tzDate` option
  (`uPlot.tzDate(new Date(ts*1e3), zone)`), so the axes agree with the days the server grouped by. If the server has no
  named zone the response omits it and the browser's is used. Text rendered by the server's templates uses the server's
  configured zone, as today.
- **Later: the browser may override the display zone.** Someone in America/New_York looking at a server in America/Denver
  can choose to see their own times. This is a display choice in the browser (kept in its storage, like the chime's
  silence), and the chart would send it as `tz` so that day buckets follow it. The server's own setting can also get a
  settings page, like the logging page. Neither is built.
- **Calendar boundaries are the one place a zone enters a query.** "The day" for the thermometers' high/low and for
  netmon's daily totals is the server's local day, as the live code defines it. For a graph's per-day buckets the
  endpoint takes an optional `tz` (an IANA name from the browser, validated with `time.LoadLocation`), defaulting to
  the server's zone. The database applies `AT TIME ZONE $tz` with that explicit parameter, never the session's
  `TimeZone` setting, so results do not depend on the server's configuration, and days with a DST change come out 23
  or 25 hours long correctly. Sub-day buckets are fixed width.
- **Naming the server's zone** *(built)*. Go's `time.Local` is named "Local", which the database cannot use. Core takes
  the IANA name from `Config.TimeZone`, then the `TZ` environment variable, then the zone `/etc/localtime` links to
  (Linux and macOS), and logs which. If none names a zone it logs a warning, and day buckets are fixed 24 hours. A
  configured name that is not a zone is logged and the search goes on. The data endpoint's default `Location` is this zone;
  `tz` is still accepted.
- **Ranges are instants chosen by the browser.** "Today" on a graph is the viewer's day, while the entity's stored day
  high/low is the server's day. For a home system these are the same zone; the difference only shows if they differ.

## 4. Suggested order

1. SPI query types and results; dblog reader (as-of, range with carry-forward, bucketing), dialect seam, and the
   `lastupdatetime` index (on existing tables too); checkpoint writing. Tests with go-sqlmock.
   Also the restore gate helper (3.9) and the run record (3.16). Adding missing columns already existed (3.15).
   **Done so far (not yet released):** the SPI types (`tracking/history.go`: `SampleAsOf`, `Samples`, `Range`,
   `Transitions`, `Bucket`, `ErrNoData`, `ErrTooManyRows`, `Schema.RestoreFn`) and the gate (`tracking/gate.go`);
   dblog's `schema` package (shared by writer and reader), the `reader` package with its `Dialect` seam, the checkpoint
   rows (`PluginConfig.CheckpointInterval`, default 1 hour, negative turns them off), nullable added columns, the
   `lastupdatetime` index on new and existing tables, and a dedicated read pool (4 connections) wired into the plugin.
   **Still to do from step 1:** the run record, the restore limiter (2 at a time) and the gate's wiring into the
   plugins; they are needed first by netmon, so they move to step 2.
2. **Netmon first** (its restore support is incomplete). Its state was read and is described in 3.16. Implement
   restore for the host (reachability and its event markers) and the interfaces (the hour of rate history, the month's
   daily totals, the address-change times), and fix the load gating.
   **Done so far in netmon (not yet released):** host restore (reachability, uptime, ping results, event markers, with the
   reachability markers derived from Transitions for rows that predate them); interface restore (state, address
   markers, the last hour of the rate ring, then the month's daily totals in the background and added to the live
   ones); the shared delta rule in `internal/traffic`; host uptime and link speed stored on interface rows; the ring's
   known-flags mask with gaps as empty slots; the dash and the gap in the interface template and `RenderRateGraph`;
   `tracking.RestoreCoordinator` replacing the load channel, so a hung restore cannot block the plugin goroutine.
   Decisions made while doing it: a restore does not restore `LastUpdateTime` (it is the process's own poll time, and
   restoring it would make dblog write a duplicate row and the entity look polled); a plugin expects a repo when it registers
   an entity, if core says a history provider is declared (see 3.9), so netmon's 10 to 55 second start delay is not
   relied on; the wait for a host and its interfaces shares one 10 second limit; the month restore uses `Range` (raw) with only the four traffic fields.
   **Run record and restore limiter (done, not yet released):** dblog writes the run record to the table `pmaas_run`:
   append-only rows `(RunId, Event, EventTime)`, a `start` row when dblog starts and a `stop` row at a clean stop, through
   the same writer and retry queue as the samples, so a start that could not be stored is stored later. The stop is
   written before the writers' context is canceled (a stop waits at most 3 seconds). The time of a run is dblog's start
   time, which is a few seconds after the process started; core does not hand plugins its own start time, and the
   difference does not matter for marking restarts. A start with no stop is a run that ended uncleanly, or is still
   going; it ended no later than the next start. `TrackableHistoryRepo.Runs(ctx, from, to)` returns the runs that overlap
   a range. The limiter (3.10): entities mark restore queries through the context (`tracking.WithRestore`, and
   `WithBackgroundRestore` for the month's daily totals, which nothing waits for); dblog's reader lets 2 of them run at
   once, 1 of those background ones, so a foreground restore always has a place and the rest of the read pool is for
   pages. A query waits for its place within the caller's own time limit.
   **Columns the table does not have yet (found on the first real run):** the writer adds the columns a newer version of an
   entity declares when it first sees the table, which can be after the entity has asked for its history, so the first
   restore after an upgrade selected columns that did not exist ("column ... does not exist", 42703) and the entities went
   live without one. The reader now treats that failure as "the table lacks some columns": it asks the database for the
   table's columns, builds the query from the entity restricted to them, and retries once. A missing field reads as its zero
   value, or as `ErrNoData` when it is the field asked for; a table with none of the columns, or without the time column,
   is `ErrNoData`. The restricted entity is remembered for 30 seconds and then the full one is tried again, so a table the
   writer has since fixed is read in full. A table that has every column costs nothing extra.
   **Address-change fallback (done, not yet released):** when the restored row has no address change time (it predates the
   columns), the restore takes it from `Transitions` of the address field: the time of the last row whose value differed
   from the one before, searched back `common.MarkerLookback` (30 days, shared with the host's reachability markers).
   Only the missing time is looked up, and a failure or no change in the window leaves it unknown ("Never") without
   failing the restore. Once the interface runs, its first row stores the time, so this only matters for the first run
   after the upgrade. Two limits: an address unchanged for longer than the window shows as unknown until it changes; and
   an interface with a mixed IPv4 and IPv6 list can show the upgrade as its last change, because the corrected sort
   order stores the list in a different order than before.
   **Still to do in netmon:** a check against a real database.
3. **Thermometers and thermostats:** restore (the day's high/low by replay, 3.5), then thermostat
   heating and cooling (3.13).
   **Restore (done, not yet released):** the environment plugin's wireless thermometers and thermostats (the two kinds that
   are tracked; remote-mirrored copies and unnamed devices are not) share `thermometer.Thermometer`, so they share the
   update logic **(verified)**. Registration calls `ExpectHistory` when a provider is declared and the entity is tracked,
   before `RegisterEntity`, and `StopExpectingHistory` if registration fails. Live updates are **held, not dropped**,
   because `ProcessNewState` runs on the plugin goroutine and must not block: the entity keeps each update with the time
   it was received (up to 1,000, oldest dropped first) and applies them in order after the restore. A goroutine waits
   on `RestoreCoordinator.StartLive` (10 seconds from registration) and enqueues "go live" on the plugin goroutine when
   it returns, which is behind the apply of the restore, so the order is restore, then held updates. The restore reads
   the day's rows (`Samples` from local midnight; about 288 rows) off the plugin goroutine and replays them through
   `applySensorData` with each row's own time, which recovers the extremes and when they happened, and the last row
   becomes the current reading, with its real time. Battery and RSSI come from the last row. Events are not published
   for replayed rows. Because the restored reading was stored already, `Data()` reports **no update time** until a live
   reading arrives, so dblog's poll skips it; otherwise a sensor that went quiet would have its last reading written
   again at every poll. A tracked sensor's `HasHumidity` is rebuilt by a `RestoreFn`, since humidity is stored as NULL
   when there is none. If a day has no rows, nothing is restored and the card waits for the first live reading, as
   before.
   **Thermostat marker (done):** `HvacStatusSince`, a new `onchange,nullable` column, is the exact time the status last
   changed as the entity saw it. A change stamps the time the update was received; the first status ever seen stamps
   nothing (unknown, stored as NULL) since when it began is not known. It is restored from the stored column (carried
   forward by the reader), else from the first of the newest rows that have the current status, else from the last
   `Transitions` of `HvacStatus` within 30 days, else left unknown. It is not part of the portable state the plugin
   announces to other nodes, so a mirrored thermostat does not have it.
   **Still to do for step 3:** the heating and cooling totals are derived by the page's data provider (step 4), so there is
   nothing more to build for them in the entity; what remains is the accuracy decision in 3.13 (poll interval or log on
   change), which changes the shape of the data the totals are computed from.
4. Detail renderers (`RegisterEntityDetailRenderer`), the `/entity/{id}` route and the title link (3.6), and the data
   endpoint with the by-type data source registration and its goroutine flow (3.7), in core and the SPI.
   **Done and released,** with the `climate` source and page for the thermometers; see "Built for step 4" in 3.7.
5. The chart component; the thermometer entity page with temperature and humidity on dual axes; the thermostat page
   with its state strip and runtime totals.
   **Done and released.** The chart component (uPlot, vendored, with the range picker, the shared controls and the Celsius or
   Fahrenheit switch) and the panels of numbers and tables. The wireless thermometer page: climate chart, period stats, daily
   table, a signal chart (battery and RSSI), and the battery block (level, last renewal, drain, and the time left from a
   discharge curve, 3.13). The thermostat page: climate chart with the setpoints, mode and eco, the heating and cooling strip and
   the eco strip, runtime totals, and a "now" block. Values are carried across buckets with no row, up to a limit (3.11).
6. **Netmon pages (built, not yet released).** The host page and the charts of its interfaces. Netmon gave its hosts no view,
   and the core finds a detail renderer by the type of an entity's view value, so each host now has a view whose value is the
   same `hostWithInterfaces` the list route draws (the interfaces carry their entity ids). Hosts are in no group, so the view
   adds nothing to the groups pages. The page: a "now" block (reachability and since when, uptime, loss, round trip time, the
   last down and partial loss times), the ping chart (average, lowest and highest round trip in milliseconds, loss on the right
   axis), a reachability strip with its legend, and for each interface its card, a traffic chart and a table of days. Interfaces
   have no pages of their own; their data comes from sources registered for `NetworkInterfaceType`, which the host page asks
   for by the interface's id.
   - **Host sources:** `current` (the live state, read on the plugin goroutine), `ping` (zero round trip is a gap: no reply),
     `state` (the strip, from the shared `timeline` package: up, down, and no data where reachability was unknown or nothing was
     heard for three poll intervals, which is the server not running).
   - **Interface sources:** `traffic` (megabits per second in and out) and `interface_daily` (bytes a day). The counters are
     cumulative, so the rate between two samples is found with the delta rule in `internal/traffic` (wrap, restart by the stored
     host uptime, the link speed cap). A range with more rows than the requester can use is read as the last row of each bucket,
     with the time of that row (`LastUpdateTime`), so the elapsed time is the real one. Samples more than a gap apart
     (three polls, or a bucket and two polls) are not compared: the traffic between them is spread over a time in which there
     may have been none, so it is a gap in the chart and not a rate. A restart inside a bucket of the traffic chart undercounts that
     bucket by what passed before the restart, a dip of one point. The daily totals are not left that way, since they are read as
     numbers: the daily query also reads the lowest counters of each day, and a day in which a counter went below the last one of
     the day before (a counter only goes up unless it started again, so this finds a reset whether or not the host's uptime was
     stored, which it was not before the column was added) is read again as rows and added up pair by pair
     (`traffic.Total`), which counts what moved before the reset as well. A day that cannot be added up (too many rows) is not
     known, and not a low number. Only reset days cost the extra query. A drop in a counter that has never been above 32 bits
     is read by the delta rule as a wrap, so on a small counter with no uptime a reset looks like a large delta (the link speed
     cap rejects it when the speed is known); the counters in use are 64-bit. Counters are not carried forward across empty buckets.
   - **Shared code.** The strip logic is `pmaas-spi/timeline` (the thermostats' strips use it too, with an offline exclusion), and
     the series query, bucket choice and response conversion are `pmaas-spi/datasource`.
   - **Interface block of the page:** its details (MAC, addresses, speed, last address change), a "Now" table (the rate, and month
     to date, which is the restore-backed value of the card, exact for the calendar month), a table for the selected period (data,
     errors and discards, sent and received; the `interface_totals` source adds up the counters' increase between the last rows of
     buckets, reading a bucket again as rows when a counter went below the last one before it), the traffic chart with a legend, a
     strip of address changes, and a bar chart of days (received and sent side by side, over the middle of each day, in the unit of 1024 that suits the bars in view; a series of the chart script marked `style: "bars"` and `convert: "bytes"`, with the chart marked `data-day-bars`; the range is the page's, so a short one, of three days or less, has the table of days instead: a `pmaas-switch` of the chart script shows its `data-view="short"` side or its `data-view="long"` side by the length of the window, and loads only the side it shows). The address changes are fixed-width marks, not segments: a new optional
     `Labels` list on a data response carries the new addresses, and the `markers` panel of the chart script draws them. Traffic
     in a period counts what moved while the server was not recording, which the chart can only show as a gap.
   - **Units and axes:** the traffic source answers in bits per second, and a series marked `convert: "bits"` is shown in the
     largest of bps, Kbps, Mbps and Gbps that its scale reaches, so the unit follows the range in view. A chart that sets
     `data-fit-axes` picks the number of steps of its axes (4 to 8, 5 unless another is clearly tighter) that leaves the least of the
     plot empty; the traffic charts do, the others are as they were. The speed shown is the SNMP ifSpeed, which stops at 4294967295
     and is shown as "At least 4.3 Gbps"; the high-speed field is not read yet.
   - **Strips with long ranges:** the timeline reads a range with more rows than it can read row by row as buckets, with the first
     and last row of each, held until the last plus the hold time. Only a gap shorter than a bucket is missed.
   - **Left for later:** a period summary and a daily table for the host's ping, outage bands on the ping chart (3.12), reading
     the high-speed field for links above 4.29 Gbps, a "By month" table, and moving the detail page's CSS, which netmon copied from
     the environment plugin, to one shared place.

## 5. Decisions so far

- Checkpoint interval: one hour. Replay is fine for the environment plugin. The data endpoint is generic, with
  data sources that plugins register by entity type (3.7). Renderer variants are preferred over media queries. Charts are self-hosted.
- Downsampling returns uniform aggregated buckets with null for empty ones, and never interpolates (3.11).
- State restore always completes (within a bounded time) before live tracking starts, for every entity; no merging (3.9).
- The Transitions primitive is wanted (3.2), for example for IP address changes.
- Order of work: netmon first, then the thermometers together with the thermostats (section 4).
- dblog keeps writing one row per poll; no skipping of unchanged samples (3.14).
- The restore gate exists only when a restore can happen (3.9).
- Netmon (3.16): event markers stored as new `onchange` columns; the counts stay "since process start" and are not
  restored; the restored baseline is always used; traffic stays as raw counters with the host's uptime stored in the
  interface rows (option 1); PMAAS restarts are marked by a run record written by dblog, not by a bit on the rows.
- Netmon safeguards (3.16): reject increases above the link speed, treat an uptime of 0 as unknown, and leave the
  slots of a gap empty, marked unknown by parallel known flags.
- Entity pages (3.6, 3.7): `/entity/{id}` and `/entity/{id}/data` are core routes; detail renderers are a second
  registration beside the list renderer; cards link by their title only; data sources are registered by entity type, run
  on the owning plugin's goroutine, and query the history repo from a tracked worker goroutine that answers on a result
  channel (built by an SPI helper that recovers panics); thermometers, then
  thermostats, then netmon.
- Proposed, not yet explicitly confirmed: the read pool (3.10) and the event timeline presentation (3.12).

## 6. Open items

- Per-entity checkpoint override (probably not needed).
- Retention and downsampling of old rows. A thermometer (5-minute poll) writes about 105,000 rows a year and a netmon
  entity (60-second poll) about 525,000, which is fine for PostgreSQL with the index; revisit if the intervals get
  shorter or the entity count grows.
- Netmon interfaces do not get pages of their own: their data is shown on the parent host's page *(decided)*. The thermostats have a page.
- A settings page for the server's time zone, and a browser-side override of the display zone (3.17).
- Netmon's month of daily totals is the heaviest restore query: about 30 days of 60-second rows, roughly 43,000 rows per
  interface, for every interface at startup. It may not finish within the restore gate's time. Live updates touch only
  today's slot, so past days could load after the gate opens and fill only the past days. Decide at implementation.
- In the month in which the new netmon columns ship, earlier rows lack the uptime, so earlier days of that month come
  from the counter-increase fallback (3.2 item 4) or are left out.
- Whether the wireless thermometers, the thermometers and the thermostats share the same extremes logic (3.5).
- The read pool size, restore limit, restore wait and query timeouts are proposals (3.9, 3.10); settle them when
  implementing.


### The environment page's days

The "By day" block of a thermostat's detail page is a `pmaas-switch` as well: the table of days for a window of three days or less (the default 24 hours has one or two rows), and a chart of days for a longer one. The daily source (`daily`) has, for a thermostat, four more columns: `heating_pct` and `cooling_pct`, the time of each as a share of the whole calendar day in the request's zone (23 to 25 hours around a clock change; today is a share of the whole day, so that a bar has one meaning across the chart), and `heating_seconds` and `cooling_seconds`. The time comes from the HVAC timeline (`timeline.Build`), so the time offline or unknown is in neither; a day with none of it observed has no value. A range with more changes than the timeline allows has the days without these columns and not an error. The chart of a thermostat is only the heating and the cooling: two bars a day from zero on one axis (`bars`, with `slot` and `slots`) with a `note` column, so that the tooltip says "Heating: 22% (5 h 12 m)". The temperature and the humidity are on the chart above, and in the table. A thermometer, which has no HVAC, shows only the table of days, for every range, with no switch. A chart of days (`data-day-bars`) has an x axis of the days, a label such as "Dec 21" under the middle of each, and every few days when they would not fit, and not the times of day of the time axis.

### Bad counter readings

A poll that comes back without the 64-bit octet counters used to be stored with the 32-bit ones, which are the lowest 32 bits of the others: a row (2026-12-09 20:53 UTC, nucd `eno1`) that was 2.8 GB where the rows on each side were 140 GB. The counter then looked reset, and the climb back counted as 137 GB of traffic on the day. Two things are done about it. The interface remembers that its device has 64-bit counters (seen in a poll, or a stored counter above 32 bits at restore) and a poll without them is not counted at all, with a warning; a device that never had them is read from the 32-bit ones. And everything that adds up stored counters (`traffic.Steps`, `traffic.Total`, the totals of the selected period, the month to date and the restore) drops a row that is a bad reading, which is one that is lower than the one before it while the next is back at or above it (`traffic.IsGlitch`), since a reset or a wrap does not come back to where it was. That repairs the history that is already stored.
