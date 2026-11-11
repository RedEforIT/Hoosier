package luaapi

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// Timestamps are Lua numbers: seconds since the Unix epoch, fractions allowed.
// The usable range is year 1 to year 9999, which keeps every formatted year at
// four digits and rejects NaN, infinities and absurd values up front.
const (
	minUnix   = -62135596800 // 0001-01-01T00:00:00Z
	maxUnix   = 253402300799 // 9999-12-31T23:59:59Z
	maxLayout = 256          // bytes in a time.format layout
	maxZone   = 64           // bytes in a zone name
)

// zoneCache keeps successfully loaded zones. The set of real zone names is
// finite, so the cache cannot grow without bound; failed lookups are not kept.
var zoneCache sync.Map // string -> *time.Location

// installTime adds the time module. clock supplies "now"; nil means the real
// clock. There is no os library in the sandbox, so this is the only way for an
// application to read the time.
func installTime(L *lua.LState, clock func() time.Time) {
	if clock == nil {
		clock = time.Now
	}
	start := clock()
	mod := L.NewTable()

	// time.now() -> whole seconds since the epoch.
	mod.RawSetString("now", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LNumber(clock().Unix()))
		return 1
	}))

	// time.now_ms() -> whole milliseconds since the epoch.
	mod.RawSetString("now_ms", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LNumber(clock().UnixMilli()))
		return 1
	}))

	// time.clock() -> seconds elapsed since this state was created. It does
	// not jump when the wall clock is adjusted, so use it to measure durations.
	mod.RawSetString("clock", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LNumber(clock().Sub(start).Seconds()))
		return 1
	}))

	// time.format(ts, layout [, zone]) -> string
	mod.RawSetString("format", L.NewFunction(func(L *lua.LState) int {
		layout := L.CheckString(2)
		if len(layout) > maxLayout {
			L.ArgError(2, fmt.Sprintf("layout is longer than %d bytes", maxLayout))
		}
		t := checkTime(L, 1, checkZone(L, 3))
		out, err := strftime(t, layout)
		if err != nil {
			L.ArgError(2, err.Error())
		}
		L.Push(lua.LString(out))
		return 1
	}))

	// time.iso(ts) -> "2023-11-14T22:13:20Z" (always UTC)
	mod.RawSetString("iso", L.NewFunction(func(L *lua.LState) int {
		t := checkTime(L, 1, time.UTC)
		L.Push(lua.LString(t.Format("2006-01-02T15:04:05Z")))
		return 1
	}))

	// time.http(ts) -> "Tue, 14 Nov 2023 22:13:20 GMT", the HTTP date format.
	mod.RawSetString("http", L.NewFunction(func(L *lua.LState) int {
		t := checkTime(L, 1, time.UTC)
		L.Push(lua.LString(t.Format("Mon, 02 Jan 2006 15:04:05 GMT")))
		return 1
	}))

	// time.date(ts [, zone]) -> table of calendar fields.
	// wday is 1 for Sunday, like Lua's os.date("*t").
	mod.RawSetString("date", L.NewFunction(func(L *lua.LState) int {
		t := checkTime(L, 1, checkZone(L, 2))
		name, offset := t.Zone()
		tbl := L.CreateTable(0, 10)
		set := func(k string, v int) { tbl.RawSetString(k, lua.LNumber(v)) }
		set("year", t.Year())
		set("month", int(t.Month()))
		set("day", t.Day())
		set("hour", t.Hour())
		set("min", t.Minute())
		set("sec", t.Second())
		set("wday", int(t.Weekday())+1)
		set("yday", t.YearDay())
		set("offset", offset)
		tbl.RawSetString("zone", lua.LString(name))
		L.Push(tbl)
		return 1
	}))

	// time.parse(s) -> timestamp, or nil and "invalid time".
	// Accepted: RFC 3339 ("2023-11-14T22:13:20Z", offsets and fractions
	// allowed) and the UTC forms "2023-11-14T22:13:20", "2023-11-14 22:13:20"
	// and "2023-11-14".
	mod.RawSetString("parse", L.NewFunction(func(L *lua.LState) int {
		s := L.CheckString(1)
		if t, ok := parseTime(s); ok {
			L.Push(lua.LNumber(float64(t.Unix()) + float64(t.Nanosecond())/1e9))
			return 1
		}
		L.Push(lua.LNil)
		L.Push(lua.LString("invalid time"))
		return 2
	}))

	L.SetGlobal("time", mod)
}

// checkTime reads argument n as a timestamp and returns it in loc.
func checkTime(L *lua.LState, n int, loc *time.Location) time.Time {
	f := float64(L.CheckNumber(n))
	if math.IsNaN(f) || math.IsInf(f, 0) || f < minUnix || f > maxUnix {
		L.ArgError(n, "timestamp out of range")
	}
	sec := math.Floor(f) // floor, so -0.5 is one second before the epoch plus 0.5
	nsec := int64((f - sec) * 1e9)
	return time.Unix(int64(sec), nsec).In(loc)
}

// checkZone reads an optional zone name (IANA, like "Europe/Berlin"). Absent,
// nil, "" and "UTC" mean UTC. "Local" is refused so a script cannot learn the
// server's own zone.
func checkZone(L *lua.LState, n int) *time.Location {
	if L.Get(n) == lua.LNil {
		return time.UTC
	}
	name := L.CheckString(n)
	switch name {
	case "", "UTC":
		return time.UTC
	case "Local":
		L.ArgError(n, "unknown time zone")
	}
	if len(name) > maxZone {
		L.ArgError(n, "unknown time zone")
	}
	if v, ok := zoneCache.Load(name); ok {
		return v.(*time.Location)
	}
	loc, err := time.LoadLocation(name) // rejects "..", leading "/" and backslashes
	if err != nil {
		L.ArgError(n, "unknown time zone")
	}
	zoneCache.Store(name, loc)
	return loc
}

func parseTime(s string) (time.Time, bool) {
	if len(s) > 64 {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano, // also accepts RFC 3339 without a fraction
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// strftime formats t with a small, locale-independent set of C-style
// directives. An unknown directive is an error, never silently copied.
//
//	%Y year  %y 2-digit year  %m month  %d day  %e day, space padded
//	%H hour (24)  %I hour (12)  %p AM/PM  %M minute  %S second
//	%j day of year  %a %A weekday name  %b %B month name  %u weekday 1=Monday
//	%Z zone abbreviation  %z +hhmm  %F date  %T time  %s epoch seconds  %% percent
func strftime(t time.Time, layout string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(layout); i++ {
		c := layout[i]
		if c != '%' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(layout) {
			return "", fmt.Errorf("layout ends with a lone %%")
		}
		switch layout[i] {
		case 'Y':
			fmt.Fprintf(&b, "%04d", t.Year())
		case 'y':
			fmt.Fprintf(&b, "%02d", t.Year()%100)
		case 'm':
			fmt.Fprintf(&b, "%02d", int(t.Month()))
		case 'd':
			fmt.Fprintf(&b, "%02d", t.Day())
		case 'e':
			fmt.Fprintf(&b, "%2d", t.Day())
		case 'H':
			fmt.Fprintf(&b, "%02d", t.Hour())
		case 'I':
			h := t.Hour() % 12
			if h == 0 {
				h = 12
			}
			fmt.Fprintf(&b, "%02d", h)
		case 'p':
			if t.Hour() < 12 {
				b.WriteString("AM")
			} else {
				b.WriteString("PM")
			}
		case 'M':
			fmt.Fprintf(&b, "%02d", t.Minute())
		case 'S':
			fmt.Fprintf(&b, "%02d", t.Second())
		case 'j':
			fmt.Fprintf(&b, "%03d", t.YearDay())
		case 'a':
			b.WriteString(t.Weekday().String()[:3])
		case 'A':
			b.WriteString(t.Weekday().String())
		case 'b':
			b.WriteString(t.Month().String()[:3])
		case 'B':
			b.WriteString(t.Month().String())
		case 'u':
			w := int(t.Weekday())
			if w == 0 {
				w = 7
			}
			fmt.Fprintf(&b, "%d", w)
		case 'Z':
			name, _ := t.Zone()
			b.WriteString(name)
		case 'z':
			b.WriteString(t.Format("-0700"))
		case 'F':
			fmt.Fprintf(&b, "%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
		case 'T':
			fmt.Fprintf(&b, "%02d:%02d:%02d", t.Hour(), t.Minute(), t.Second())
		case 's':
			fmt.Fprintf(&b, "%d", t.Unix())
		case '%':
			b.WriteByte('%')
		default:
			return "", fmt.Errorf("unknown directive %%%c", layout[i])
		}
	}
	return b.String(), nil
}
