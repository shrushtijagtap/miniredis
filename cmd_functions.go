package miniredis

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	lua "github.com/yuin/gopher-lua"
	luajson "github.com/alicebob/miniredis/v2/gopher-json"
	"github.com/alicebob/miniredis/v2/server"
)

func commandsFunctions(m *Miniredis) {
	m.srv.Register("FUNCTION", m.cmdFunction)
	m.srv.Register("FCALL", m.cmdFcall)
	m.srv.Register("FCALL_RO", m.cmdFcallRo, server.ReadOnlyOption())
}

type functionDefinition struct {
	name        string
	libraryName string
	description string
}

type functionLibrary struct {
	name      string
	engine    string
	source    string
	body      string
	functions map[string]*functionDefinition
}

type functionCommandOptions struct {
	subcmd      string
	replace     bool
	withCode    bool
	source      string
	libraryName string
}

type functionRegistration struct {
	callback    *lua.LFunction
	description string
}

func initLuaState(l *lua.LState) {
	for _, pair := range []struct {
		n string
		f lua.LGFunction
	}{
		{lua.LoadLibName, lua.OpenPackage},
		{lua.BaseLibName, lua.OpenBase},
		{lua.CoroutineLibName, lua.OpenCoroutine},
		{lua.TabLibName, lua.OpenTable},
		{lua.StringLibName, lua.OpenString},
		{lua.MathLibName, lua.OpenMath},
		{lua.DebugLibName, lua.OpenDebug},
	} {
		if err := l.CallByParam(lua.P{
			Fn:      l.NewFunction(pair.f),
			NRet:    0,
			Protect: true,
		}, lua.LString(pair.n)); err != nil {
			panic(err)
		}
	}

	luajson.Preload(l)
	requireGlobal(l, "cjson", "json")
}

func parseLuaKeysAndArgs(c *server.Peer, args []string) ([]string, []string, bool) {
	keysS, args := args[0], args[1:]
	keysLen, err := strconv.Atoi(keysS)
	if err != nil {
		c.WriteError(msgInvalidInt)
		return nil, nil, false
	}
	if keysLen < 0 {
		c.WriteError(msgNegativeKeysNumber)
		return nil, nil, false
	}
	if keysLen > len(args) {
		c.WriteError(msgInvalidKeysNumber)
		return nil, nil, false
	}

	return args[:keysLen], args[keysLen:], true
}

func luaStringTable(l *lua.LState, values []string) *lua.LTable {
	t := l.NewTable()
	for i, v := range values {
		l.RawSet(t, lua.LNumber(i+1), lua.LString(v))
	}
	return t
}

func luaRegisterFunctionCollector(registered map[string]functionRegistration) lua.LGFunction {
	return func(l *lua.LState) int {
		var (
			name        string
			description string
			callback    *lua.LFunction
		)

		switch l.GetTop() {
		case 2:
			name = l.CheckString(1)
			cb, ok := l.Get(2).(*lua.LFunction)
			if !ok {
				l.Error(lua.LString("FUNCTION LOAD expects a callback function"), 1)
				return 0
			}
			callback = cb
		case 1:
			opts, ok := l.Get(1).(*lua.LTable)
			if !ok {
				l.Error(lua.LString("FUNCTION LOAD expects either (name, callback) or a table argument"), 1)
				return 0
			}

			nameVal := opts.RawGetString("function_name")
			if nameVal.Type() == lua.LTNil {
				nameVal = opts.RawGetString("name")
			}
			if nameVal.Type() != lua.LTString {
				l.Error(lua.LString("FUNCTION LOAD expects function_name"), 1)
				return 0
			}
			name = nameVal.String()

			descVal := opts.RawGetString("description")
			if descVal.Type() != lua.LTNil {
				if descVal.Type() != lua.LTString {
					l.Error(lua.LString("FUNCTION LOAD description must be a string"), 1)
					return 0
				}
				description = descVal.String()
			}

			cbVal := opts.RawGetString("callback")
			cb, ok := cbVal.(*lua.LFunction)
			if !ok {
				l.Error(lua.LString("FUNCTION LOAD expects callback"), 1)
				return 0
			}
			callback = cb
		default:
			l.Error(lua.LString("wrong number of arguments to redis.register_function"), 1)
			return 0
		}

		if name == "" {
			l.Error(lua.LString("FUNCTION LOAD expects non-empty function name"), 1)
			return 0
		}
		if _, ok := registered[name]; ok {
			l.Error(lua.LString(fmt.Sprintf("FUNCTION LOAD duplicate function '%s'", name)), 1)
			return 0
		}

		registered[name] = functionRegistration{callback: callback, description: description}
		return 0
	}
}

func parseFunctionLibrarySource(source string) (libName, body string, err error) {
	parts := strings.SplitN(source, "\n", 2)
	if len(parts) == 0 {
		return "", "", fmt.Errorf("ERR Missing library metadata")
	}

	header := strings.TrimSuffix(parts[0], "\r")
	if !strings.HasPrefix(header, "#!lua") {
		return "", "", fmt.Errorf("ERR Missing library metadata")
	}

	fields := strings.Fields(header)
	for _, field := range fields[1:] {
		if strings.HasPrefix(field, "name=") {
			libName = strings.TrimPrefix(field, "name=")
			break
		}
	}

	if libName == "" {
		return "", "", fmt.Errorf("ERR Missing library name")
	}

	if len(parts) == 2 {
		body = parts[1]
	}
	return libName, body, nil
}

func applyLuaGlobals(l *lua.LState, keys, argv []string) {
	l.SetGlobal("KEYS", luaStringTable(l, keys))
	l.SetGlobal("ARGV", luaStringTable(l, argv))
}

func restoreLuaRespState(c *server.Peer, oldresp bool) {
	c.Resp3 = oldresp
	c.SwitchResp3 = nil
}

func parseFunctionLibrary(source string) (*functionLibrary, error) {
	libName, body, err := parseFunctionLibrarySource(source)
	if err != nil {
		return nil, err
	}

	l := lua.NewState(lua.Options{SkipOpenLibs: true})
	defer l.Close()
	initLuaState(l)

	registered := map[string]functionRegistration{}
	redisMod := l.NewTable()
	redisMod.RawSetString("register_function", l.NewFunction(luaRegisterFunctionCollector(registered)))
	l.SetGlobal("redis", redisMod)

	_ = doScript(l, protectGlobals)
	if err := doScript(l, body); err != nil {
		return nil, err
	}

	if len(registered) == 0 {
		return nil, fmt.Errorf("ERR No functions registered in library")
	}

	defs := map[string]*functionDefinition{}
	for name, fn := range registered {
		defs[name] = &functionDefinition{
			name:        name,
			libraryName: libName,
			description: fn.description,
		}
	}

	return &functionLibrary{
		name:      libName,
		engine:    "LUA",
		source:    source,
		body:      body,
		functions: defs,
	}, nil
}

func buildFunctionRedisModule(l *lua.LState, redisFuncs map[string]lua.LGFunction, redisConstants map[string]lua.LValue, registered map[string]functionRegistration) {
	redisMod := l.NewTable()
	for name, rf := range redisFuncs {
		redisMod.RawSetString(name, l.NewFunction(rf))
	}
	for name, rv := range redisConstants {
		redisMod.RawSetString(name, rv)
	}
	redisMod.RawSetString("register_function", l.NewFunction(luaRegisterFunctionCollector(registered)))
	l.SetGlobal("redis", redisMod)
	l.SetGlobal("os", l.SetFuncs(l.NewTable(), mkLuaOS()))
	_ = doScript(l, protectGlobals)
}

func parseFunctionCommand(c *server.Peer, args []string) (functionCommandOptions, bool) {
	options := functionCommandOptions{subcmd: strings.ToLower(args[0])}
	args = args[1:]

	switch options.subcmd {
	case "load":
		switch len(args) {
		case 1:
			options.source = args[0]
		case 2:
			if strings.ToUpper(args[0]) != "REPLACE" {
				setDirty(c)
				c.WriteError(fmt.Sprintf(msgFFunctionUsage, "LOAD"))
				return functionCommandOptions{}, false
			}
			options.replace = true
			options.source = args[1]
		default:
			setDirty(c)
			c.WriteError(fmt.Sprintf(msgFFunctionUsage, "LOAD"))
			return functionCommandOptions{}, false
		}
	case "list":
		if len(args) > 1 {
			setDirty(c)
			c.WriteError(fmt.Sprintf(msgFFunctionUsage, "LIST"))
			return functionCommandOptions{}, false
		}
		if len(args) == 1 {
			if strings.ToUpper(args[0]) != "WITHCODE" {
				setDirty(c)
				c.WriteError(fmt.Sprintf(msgFFunctionUsage, "LIST"))
				return functionCommandOptions{}, false
			}
			options.withCode = true
		}
	case "delete":
		if len(args) != 1 {
			setDirty(c)
			c.WriteError(fmt.Sprintf(msgFFunctionUsage, "DELETE"))
			return functionCommandOptions{}, false
		}
		options.libraryName = args[0]
	case "flush":
		if len(args) == 1 {
			switch strings.ToUpper(args[0]) {
			case "SYNC", "ASYNC":
				args = args[1:]
			}
		}
		if len(args) != 0 {
			setDirty(c)
			c.WriteError(msgFunctionFlush)
			return functionCommandOptions{}, false
		}
	default:
		setDirty(c)
		c.WriteError(fmt.Sprintf(msgFFunctionUsageSimple, strings.ToUpper(options.subcmd)))
		return functionCommandOptions{}, false
	}

	return options, true
}

func (m *Miniredis) addFunctionLibrary(lib *functionLibrary, replace bool) error {
	if _, exists := m.functionLibraries[lib.name]; exists && !replace {
		return fmt.Errorf("ERR Library '%s' already exists", lib.name)
	}

	for fnName := range lib.functions {
		existing, exists := m.functionByName[fnName]
		if !exists {
			continue
		}
		if replace && existing.libraryName == lib.name {
			continue
		}
		return fmt.Errorf("ERR Function '%s' already exists", fnName)
	}

	if replace {
		m.deleteFunctionLibrary(lib.name)
	}

	m.functionLibraries[lib.name] = lib
	for fnName, fn := range lib.functions {
		m.functionByName[fnName] = fn
	}
	return nil
}

func (m *Miniredis) clearFunctionLibraries() {
	m.functionLibraries = map[string]*functionLibrary{}
	m.functionByName = map[string]*functionDefinition{}
}

func (m *Miniredis) deleteFunctionLibrary(name string) {
	lib, ok := m.functionLibraries[name]
	if !ok {
		return
	}
	for fn := range lib.functions {
		delete(m.functionByName, fn)
	}
	delete(m.functionLibraries, name)
}

func (m *Miniredis) sortedFunctionLibraryNames() []string {
	names := make([]string, 0, len(m.functionLibraries))
	for name := range m.functionLibraries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sortedFunctionNames(functions map[string]*functionDefinition) []string {
	names := make([]string, 0, len(functions))
	for name := range functions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func writeFunctionDescription(c *server.Peer, fn *functionDefinition) {
	entryLen := 2
	if fn.description != "" {
		entryLen = 4
	}
	c.WriteLen(entryLen)
	c.WriteBulk("name")
	c.WriteBulk(fn.name)
	if fn.description != "" {
		c.WriteBulk("description")
		c.WriteBulk(fn.description)
	}
}

func (m *Miniredis) writeFunctionList(c *server.Peer, withCode bool) {
	libNames := m.sortedFunctionLibraryNames()
	c.WriteLen(len(libNames))
	for _, name := range libNames {
		lib := m.functionLibraries[name]
		fields := 6
		if withCode {
			fields = 8
		}
		c.WriteLen(fields)
		c.WriteBulk("library_name")
		c.WriteBulk(lib.name)
		c.WriteBulk("engine")
		c.WriteBulk(lib.engine)
		c.WriteBulk("functions")

		fnNames := sortedFunctionNames(lib.functions)
		c.WriteLen(len(fnNames))
		for _, fnName := range fnNames {
			writeFunctionDescription(c, lib.functions[fnName])
		}

		if withCode {
			c.WriteBulk("library_code")
			c.WriteBulk(lib.source)
		}
	}
}

func (m *Miniredis) lookupFunction(name string) (*functionDefinition, *functionLibrary, error) {
	fn, ok := m.functionByName[name]
	if !ok {
		return nil, nil, fmt.Errorf(msgNoFunctionFound)
	}
	lib, ok := m.functionLibraries[fn.libraryName]
	if !ok {
		return nil, nil, fmt.Errorf(msgNoLibraryFound)
	}
	return fn, lib, nil
}

func (m *Miniredis) runLuaFunction(c *server.Peer, fn *functionDefinition, lib *functionLibrary, readOnly bool, args []string) {
	l := lua.NewState(lua.Options{SkipOpenLibs: true})
	defer l.Close()
	initLuaState(l)

	keys, argv, ok := parseLuaKeysAndArgs(c, args)
	if !ok {
		return
	}
	applyLuaGlobals(l, keys, argv)

	redisFuncs, redisConstants := mkLua(m.srv, c, fn.name, readOnly)
	registered := map[string]functionRegistration{}
	buildFunctionRedisModule(l, redisFuncs, redisConstants, registered)
	if err := doScript(l, lib.body); err != nil {
		c.WriteError(err.Error())
		return
	}

	loaded, ok := registered[fn.name]
	if !ok {
		c.WriteError(msgNoFunctionFound)
		return
	}

	oldresp := c.Resp3
	defer restoreLuaRespState(c, oldresp)
	l.Push(loaded.callback)
	l.Push(luaStringTable(l, keys))
	l.Push(luaStringTable(l, argv))
	if err := l.PCall(2, 1, nil); err != nil {
		c.WriteError(errLuaParseError(err))
		return
	}

	luaToRedis(l, c, l.Get(-1))
}

func (m *Miniredis) cmdFunction(c *server.Peer, cmd string, args []string) {
	if !m.isValidCMD(c, cmd, args, atLeast(1)) {
		return
	}

	ctx := getCtx(c)
	if ctx.nested {
		c.WriteError(msgNotFromScripts(ctx.nestedSHA))
		return
	}

	options, ok := parseFunctionCommand(c, args)
	if !ok {
		return
	}

	withTx(m, c, func(c *server.Peer, ctx *connCtx) {
		switch options.subcmd {
		case "load":
			lib, err := parseFunctionLibrary(options.source)
			if err != nil {
				c.WriteError(err.Error())
				return
			}

			if err := m.addFunctionLibrary(lib, options.replace); err != nil {
				c.WriteError(err.Error())
				return
			}

			c.WriteBulk(lib.name)
		case "list":
			m.writeFunctionList(c, options.withCode)
		case "delete":
			if _, ok := m.functionLibraries[options.libraryName]; !ok {
				c.WriteError(msgNoLibraryFound)
				return
			}
			m.deleteFunctionLibrary(options.libraryName)
			c.WriteOK()
		case "flush":
			m.clearFunctionLibraries()
			c.WriteOK()
		}
	})
}

func (m *Miniredis) cmdFcallShared(c *server.Peer, cmd string, readOnly bool, args []string) {
	if !m.isValidCMD(c, cmd, args, atLeast(2)) {
		return
	}

	ctx := getCtx(c)
	if ctx.nested {
		c.WriteError(msgNotFromScripts(ctx.nestedSHA))
		return
	}

	fName, args := args[0], args[1:]

	withTx(m, c, func(c *server.Peer, ctx *connCtx) {
		fn, lib, err := m.lookupFunction(fName)
		if err != nil {
			c.WriteError(err.Error())
			return
		}

		m.runLuaFunction(c, fn, lib, readOnly, args)
	})
}

func (m *Miniredis) cmdFcall(c *server.Peer, cmd string, args []string) {
	m.cmdFcallShared(c, cmd, false, args)
}

func (m *Miniredis) cmdFcallRo(c *server.Peer, cmd string, args []string) {
	m.cmdFcallShared(c, cmd, true, args)
}
