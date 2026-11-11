package luaapi_test

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"git.initstack.org/initstack/Hoosier/internal/luaapi"
	"git.initstack.org/initstack/Hoosier/internal/luavm"
)

// 1700000000 = Tuesday 2023-11-14 22:13:20 UTC, day 318 of the year.
const testEpoch = 1700000000

func newTimeState(t *testing.T, clock func() time.Time) *lua.LState {
	t.Helper()
	L := luavm.New(t.TempDir())
	luaapi.Install(L, luaapi.Deps{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clock:  clock,
	})
	t.Cleanup(L.Close)
	return L
}

func wantString(t *testing.T, L *lua.LState, expr, want string) {
	t.Helper()
	got := eval(t, L, expr)
	s, ok := got.(lua.LString)
	if !ok || string(s) != want {
		t.Errorf("%s\n got %v (%T)\nwant %q", expr, got, got, want)
	}
}

func wantNumber(t *testing.T, L *lua.LState, expr string, want float64) {
	t.Helper()
	got := eval(t, L, expr)
	n, ok := got.(lua.LNumber)
	if !ok || float64(n) != want {
		t.Errorf("%s\n got %v (%T)\nwant %v", expr, got, got, want)
	}
}

func TestTimeClockFunctions(t *testing.T) {
	cur := time.Unix(testEpoch, 250_000_000).UTC()
	L := newTimeState(t, func() time.Time { return cur })

	wantNumber(t, L, `time.now()`, testEpoch)
	wantNumber(t, L, `time.now_ms()`, testEpoch*1000+250)
	wantNumber(t, L, `time.clock()`, 0)

	cur = cur.Add(1500 * time.Millisecond)
	wantNumber(t, L, `time.clock()`, 1.5)
	wantNumber(t, L, `time.now()`, testEpoch+1)
}

func TestTimeRealClockByDefault(t *testing.T) {
	L := newTimeState(t, nil)
	before := time.Now().Unix()
	got := float64(eval(t, L, `time.now()`).(lua.LNumber))
	after := time.Now().Unix()
	if got < float64(before) || got > float64(after) {
		t.Errorf("time.now() = %v, want between %d and %d", got, before, after)
	}
}

func TestTimeFormatDirectives(t *testing.T) {
	L := newTimeState(t, nil)
	cases := map[string]string{
		`time.format(1700000000, "%Y-%m-%d %H:%M:%S")`: "2023-11-14 22:13:20",
		`time.format(1700000000, "%F %T")`:             "2023-11-14 22:13:20",
		`time.format(1700000000, "%a %A %b %B")`:       "Tue Tuesday Nov November",
		`time.format(1700000000, "%I:%M %p")`:          "10:13 PM",
		`time.format(1700000000, "%y|%e|%j|%u")`:       "23|14|318|2",
		`time.format(1700000000, "%s")`:                "1700000000",
		`time.format(1700000000, "%Z %z")`:             "UTC +0000",
		`time.format(1700000000, "100%% sure")`:        "100% sure",
		`time.format(1700000000, "no directives")`:     "no directives",
		`time.format(1700000000, "")`:                  "",
		`time.format(0, "%I %p")`:                      "12 AM",
		`time.format(43200, "%I %p")`:                  "12 PM",
		`time.format(1700000000, "%e", "UTC")`:         "14",
		`time.format(1700000000, "%Y", nil)`:           "2023",
	}
	for expr, want := range cases {
		wantString(t, L, expr, want)
	}
}

func TestTimeFormatSingleDigitDayIsSpacePadded(t *testing.T) {
	L := newTimeState(t, nil)
	// 2023-11-05 00:00:00 UTC
	wantString(t, L, `time.format(1699142400, "[%e] [%d]")`, "[ 5] [05]")
}

func TestTimeFormatTimeZone(t *testing.T) {
	if _, err := time.LoadLocation("America/New_York"); err != nil {
		t.Skipf("no tz database on this machine: %v", err)
	}
	L := newTimeState(t, nil)
	wantString(t, L, `time.format(1700000000, "%F %T %Z %z", "America/New_York")`, "2023-11-14 17:13:20 EST -0500")
	// Same instant, calendar day differs by zone.
	wantString(t, L, `time.format(1700000000, "%F %T", "Asia/Tokyo")`, "2023-11-15 07:13:20")
	if err := L.DoString(`
		local d = time.date(1700000000, "America/New_York")
		assert(d.hour == 17 and d.offset == -18000 and d.zone == "EST")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTimeIsoAndHTTP(t *testing.T) {
	L := newTimeState(t, nil)
	wantString(t, L, `time.iso(0)`, "1970-01-01T00:00:00Z")
	wantString(t, L, `time.iso(1700000000)`, "2023-11-14T22:13:20Z")
	wantString(t, L, `time.http(1700000000)`, "Tue, 14 Nov 2023 22:13:20 GMT")
	wantString(t, L, `time.http(0)`, "Thu, 01 Jan 1970 00:00:00 GMT")
}

func TestTimeDateTable(t *testing.T) {
	L := newTimeState(t, nil)
	if err := L.DoString(`
		local d = time.date(1700000000)
		assert(d.year == 2023 and d.month == 11 and d.day == 14, "date")
		assert(d.hour == 22 and d.min == 13 and d.sec == 20, "clock")
		assert(d.wday == 3, "wday: Sunday is 1, Tuesday is 3")
		assert(d.yday == 318, "yday")
		assert(d.offset == 0 and d.zone == "UTC", "zone")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTimeBeforeEpochAndFractions(t *testing.T) {
	L := newTimeState(t, nil)
	wantString(t, L, `time.format(-1, "%F %T")`, "1969-12-31 23:59:59")
	// -0.5 is half a second before the epoch, so the second field is 59.
	wantString(t, L, `time.format(-0.5, "%S")`, "59")
	wantString(t, L, `time.format(1700000000.9, "%S")`, "20")
}

func TestTimeParse(t *testing.T) {
	L := newTimeState(t, nil)
	cases := map[string]float64{
		`time.parse("2023-11-14T22:13:20Z")`:      testEpoch,
		`time.parse("2023-11-14T17:13:20-05:00")`: testEpoch,
		`time.parse("2023-11-14T22:13:20.5Z")`:    testEpoch + 0.5,
		`time.parse("2023-11-14T22:13:20")`:       testEpoch,
		`time.parse("2023-11-14 22:13:20")`:       testEpoch,
		`time.parse("2023-11-14")`:                1699920000,
		`time.parse("1970-01-01")`:                0,
	}
	for expr, want := range cases {
		wantNumber(t, L, expr, want)
	}
}

func TestTimeParseRejectsGarbage(t *testing.T) {
	L := newTimeState(t, nil)
	if err := L.DoString(`
		for _, s in ipairs({
			"", "yesterday", "2023-13-01", "2023-02-30", "2023-11-14T25:00:00Z",
			"2023-11-14 extra", "11/14/2023", string.rep("2", 100),
		}) do
			local v, err = time.parse(s)
			assert(v == nil, "accepted: " .. s)
			assert(err == "invalid time", "error text for: " .. s)
		end
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTimeRoundTrip(t *testing.T) {
	L := newTimeState(t, nil)
	if err := L.DoString(`
		for _, ts in ipairs({0, 1, 86399, 1700000000, 951782400, 4102444800, -86400}) do
			assert(time.parse(time.iso(ts)) == ts, "round trip failed for " .. ts)
		end
	`); err != nil {
		t.Fatal(err)
	}
}

func TestTimeRejectsBadArguments(t *testing.T) {
	L := newTimeState(t, nil)
	mustFail(t, L, `return time.format(0/0, "%Y")`, "timestamp out of range")
	mustFail(t, L, `return time.format(1/0, "%Y")`, "timestamp out of range")
	mustFail(t, L, `return time.format(-1/0, "%Y")`, "timestamp out of range")
	mustFail(t, L, `return time.format(1e15, "%Y")`, "timestamp out of range")
	mustFail(t, L, `return time.format(-1e15, "%Y")`, "timestamp out of range")
	mustFail(t, L, `return time.iso(253402300800)`, "timestamp out of range")
	mustFail(t, L, `return time.date("soon")`, "number expected")
	mustFail(t, L, `return time.format(0)`, "string expected")
	mustFail(t, L, `return time.format(0, "%Q")`, "unknown directive")
	mustFail(t, L, `return time.format(0, "abc%")`, "lone %")
	mustFail(t, L, `return time.format(0, string.rep("x", 257))`, "longer than")
	mustFail(t, L, `return time.parse()`, "string expected")
}

func TestTimeRangeEdgesAreAccepted(t *testing.T) {
	L := newTimeState(t, nil)
	wantString(t, L, `time.iso(253402300799)`, "9999-12-31T23:59:59Z")
	wantString(t, L, `time.iso(-62135596800)`, "0001-01-01T00:00:00Z")
}

func TestTimeRejectsBadZones(t *testing.T) {
	L := newTimeState(t, nil)
	for _, zone := range []string{
		"Mars/Base",
		"Local", // would reveal the server's own zone
		"../etc/passwd",
		"/etc/passwd",
		`..\\windows`,
		strings.Repeat("A", 65),
	} {
		code := `return time.format(0, "%Y", "` + zone + `")`
		mustFail(t, L, code, "unknown time zone")
	}
	mustFail(t, L, `return time.date(0, 5)`, "unknown time zone")
}

func TestTimeModuleIsPerStateAndFrozenClockDoesNotLeak(t *testing.T) {
	a := time.Unix(1000, 0).UTC()
	b := time.Unix(2000, 0).UTC()
	La := newTimeState(t, func() time.Time { return a })
	Lb := newTimeState(t, func() time.Time { return b })
	wantNumber(t, La, `time.now()`, 1000)
	wantNumber(t, Lb, `time.now()`, 2000)
}
