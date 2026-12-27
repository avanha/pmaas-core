package core

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/avanha/pmaas-core/config"
	"github.com/avanha/pmaas-spi"
)

func machine(env map[string]string, link string) zoneEnvironment {
	return zoneEnvironment{
		getenv: func(name string) string { return env[name] },
		readlink: func(path string) (string, error) {
			if path == "/etc/localtime" && link != "" {
				return link, nil
			}

			return "", errors.New("no such link")
		},
	}
}

func TestResolveServerZone_TakesTheConfiguredNameFirstThenTZThenTheLocaltimeLink(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		env        map[string]string
		link       string
		want       string
		from       string
	}{
		{"configured wins", "America/Denver", map[string]string{"TZ": "Asia/Tokyo"}, "/usr/share/zoneinfo/Europe/Paris", "America/Denver", "the configured TimeZone"},
		{"TZ next", "", map[string]string{"TZ": "Asia/Tokyo"}, "/usr/share/zoneinfo/Europe/Paris", "Asia/Tokyo", "the TZ environment variable"},
		{"TZ with a colon", "", map[string]string{"TZ": ":Asia/Tokyo"}, "", "Asia/Tokyo", "the TZ environment variable"},
		{"the Linux link", "", nil, "/usr/share/zoneinfo/America/New_York", "America/New_York", "/etc/localtime"},
		{"the macOS link", "", nil, "/var/db/timezone/zoneinfo/America/New_York", "America/New_York", "/etc/localtime"},
		{"a relative link", "", nil, "../usr/share/zoneinfo/Europe/Paris", "Europe/Paris", "/etc/localtime"},
		{"a posix directory is not part of the name", "", nil, "/usr/share/zoneinfo/posix/Europe/Paris", "Europe/Paris", "/etc/localtime"},
	}

	for _, c := range cases {
		location, from, err := resolveServerZone(c.configured, machine(c.env, c.link))

		if err != nil || location == nil || location.String() != c.want || from != c.from {
			t.Errorf("%s: got %v from %q (%v)", c.name, location, from, err)
		}
	}
}

func TestResolveServerZone_SkipsWhatIsNotAZoneAndGivesNilWhenNothingIs(t *testing.T) {
	// A bad configured name is reported, and the search goes on.
	location, from, err := resolveServerZone("Mars/Olympus", machine(map[string]string{"TZ": "Asia/Tokyo"}, ""))

	if location == nil || location.String() != "Asia/Tokyo" || from != "the TZ environment variable" || err == nil ||
		!strings.Contains(err.Error(), "Mars/Olympus") {
		t.Errorf("%v %q %v", location, from, err)
	}

	// "Local" is not a name a database can use, however it arrives.
	for name, m := range map[string]zoneEnvironment{
		"TZ is Local":        machine(map[string]string{"TZ": "Local"}, ""),
		"TZ is a POSIX rule": machine(map[string]string{"TZ": "XYZ5ABC,M3.2.0,M11.1.0"}, ""),
		"no link":            machine(nil, ""),
		"link to no zone":    machine(nil, "/etc/some/other/file"),
		"link to a bad zone": machine(nil, "/usr/share/zoneinfo/Not/AZone"),
	} {
		if location, _, _ := resolveServerZone("", m); location != nil {
			t.Errorf("%s: expected no zone, got %v", name, location)
		}
	}

	if location, _, err := resolveServerZone("Local", machine(nil, "")); location != nil || err == nil {
		t.Errorf("a configured \"Local\" is not a name: %v %v", location, err)
	}
}

func TestServerLocation_IsTheResolvedZoneAndTimeLocalWhenThereIsNone(t *testing.T) {
	p := &PMAAS{}

	if p.serverLocation() != time.Local {
		t.Error("with no zone, the process's own is used, so that nothing has to handle a missing one")
	}

	p.serverZone = mustLoad(t, "America/Denver")

	if p.serverLocation().String() != "America/Denver" {
		t.Errorf("got %v", p.serverLocation())
	}
}

func newTestConfig(zone string) *config.Config {
	c := config.NewConfig()
	c.TimeZone = zone

	return c
}

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()

	location, err := time.LoadLocation(name)

	if err != nil {
		t.Fatal(err)
	}

	return location
}

func TestEntityData_DefaultsToTheServersZoneAndSaysWhichZoneItUsed(t *testing.T) {
	f := newPageFixture(t)
	f.p.serverZone = mustLoad(t, "America/Denver")

	var got spi.DataRequest

	f.addDataSource("climate", func(id string, request spi.DataRequest) <-chan spi.DataResult {
		got = request

		return resultOf(spi.DataResult{})(id, request)
	})

	response := f.getData("source=climate")

	if got.Location.String() != "America/Denver" {
		t.Errorf("a request with no tz is in the server's zone, got %v", got.Location)
	}

	if !strings.Contains(response.Body.String(), `"timeZone":"America/Denver"`) {
		t.Errorf("the response says which zone it used: %s", response.Body.String())
	}

	response = f.getData("source=climate&tz=Asia/Tokyo")

	if got.Location.String() != "Asia/Tokyo" || !strings.Contains(response.Body.String(), `"timeZone":"Asia/Tokyo"`) {
		t.Errorf("a tz in the request is used when it is given: %v %s", got.Location, response.Body.String())
	}
}

func TestEntityData_WithNoNamedZoneTheResponseHasNoTimeZone(t *testing.T) {
	f := newPageFixture(t)
	f.addDataSource("climate", resultOf(spi.DataResult{}))

	if strings.Contains(f.getData("source=climate").Body.String(), "timeZone") {
		t.Error("\"Local\" means nothing to a browser, so it is left out")
	}
}

// resolveZone logs, and does not fail the start, when the zone cannot be named.
func TestResolveZone_LogsAndGoesOnWithoutAZone(t *testing.T) {
	var log strings.Builder

	p := &PMAAS{log: slog.New(slog.NewTextHandler(io.MultiWriter(&log), nil)), config: newTestConfig("")}
	p.resolveZone(machine(nil, ""))

	if p.serverZone != nil || !strings.Contains(log.String(), "no name") {
		t.Errorf("%v %s", p.serverZone, log.String())
	}

	log.Reset()
	p.config = newTestConfig("America/Denver")
	p.resolveZone(machine(nil, ""))

	if p.serverZone == nil || !strings.Contains(log.String(), "America/Denver") {
		t.Errorf("%v %s", p.serverZone, log.String())
	}
}
