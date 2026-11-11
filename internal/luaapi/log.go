package luaapi

import (
	"context"
	"log/slog"

	lua "github.com/yuin/gopher-lua"
)

const maxLogFields = 16

func installLog(L *lua.LState, lg *slog.Logger) {
	if lg == nil {
		lg = slog.Default()
	}
	levels := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	}
	mod := L.NewTable()
	for name, level := range levels {
		level := level
		mod.RawSetString(name, L.NewFunction(func(L *lua.LState) int {
			msg := L.CheckString(1)
			var attrs []any
			if t, ok := L.Get(2).(*lua.LTable); ok {
				t.ForEach(func(k, v lua.LValue) {
					if len(attrs) < maxLogFields {
						attrs = append(attrs, slog.String(k.String(), v.String()))
					}
				})
			}
			lg.Log(context.Background(), level, msg, attrs...)
			return 0
		}))
	}
	L.SetGlobal("log", mod)
}
