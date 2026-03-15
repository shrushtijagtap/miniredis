package miniredis

import (
	"testing"

	"github.com/alicebob/miniredis/v2/proto"
)

func TestFunctionAndFcall(t *testing.T) {
	_, c := runWithClient(t)

	library := `#!lua name=mylib
redis.register_function('echo', function(keys, args)
  return {keys[1], args[1]}
end)

redis.register_function({
  function_name='sum',
  description='sum two ints',
  callback=function(keys, args)
    return tonumber(args[1]) + tonumber(args[2])
  end,
})
`

	mustDo(t, c,
		"FUNCTION", "LOAD", library,
		proto.String("mylib"),
	)

	mustDo(t, c,
		"FUNCTION", "LIST",
		proto.Array(
			proto.Array(
				proto.String("library_name"),
				proto.String("mylib"),
				proto.String("engine"),
				proto.String("LUA"),
				proto.String("functions"),
				proto.Array(
					proto.Array(
						proto.String("name"),
						proto.String("echo"),
					),
					proto.Array(
						proto.String("name"),
						proto.String("sum"),
						proto.String("description"),
						proto.String("sum two ints"),
					),
				),
			),
		),
	)

	mustContain(t, c,
		"FUNCTION", "LIST", "WITHCODE",
		"#!lua name=mylib",
	)

	mustDo(t, c,
		"FCALL", "echo", "1", "key1", "arg1",
		proto.Strings("key1", "arg1"),
	)

	mustDo(t, c,
		"FCALL", "sum", "0", "40", "2",
		proto.Int(42),
	)

	mustDo(t, c,
		"FUNCTION", "LOAD", library,
		proto.Error("ERR Library 'mylib' already exists"),
	)

	replaced := `#!lua name=mylib
redis.register_function('sum', function(keys, args)
  return tonumber(args[1]) - tonumber(args[2])
end)
`

	mustDo(t, c,
		"FUNCTION", "LOAD", "REPLACE", replaced,
		proto.String("mylib"),
	)

	mustDo(t, c,
		"FCALL", "sum", "0", "44", "2",
		proto.Int(42),
	)

	mustDo(t, c,
		"FCALL", "echo", "0",
		proto.Error(msgNoFunctionFound),
	)

	mustOK(t, c,
		"FUNCTION", "DELETE", "mylib",
	)

	mustDo(t, c,
		"FUNCTION", "DELETE", "mylib",
		proto.Error(msgNoLibraryFound),
	)

	mustDo(t, c,
		"FCALL", "sum", "0", "1", "1",
		proto.Error(msgNoFunctionFound),
	)
}

func TestFunctionFlushAndErrors(t *testing.T) {
	_, c := runWithClient(t)

	mustDo(t, c,
		"FUNCTION", "LOAD", "return 1",
		proto.Error("ERR Missing library metadata"),
	)

	mustDo(t, c,
		"FUNCTION", "FOO",
		proto.Error("ERR unknown subcommand 'FOO'. Try FUNCTION HELP."),
	)

	mustDo(t, c,
		"FUNCTION", "FLUSH", "invalid",
		proto.Error(msgFunctionFlush),
	)

	library := `#!lua name=flushlib
redis.register_function('f1', function(keys, args)
  return 1
end)
`

	mustDo(t, c,
		"FUNCTION", "LOAD", library,
		proto.String("flushlib"),
	)

	mustOK(t, c,
		"FUNCTION", "FLUSH",
	)

	mustDo(t, c,
		"FUNCTION", "LIST",
		proto.Array(),
	)

	mustDo(t, c,
		"FUNCTION", "LOAD", library,
		proto.String("flushlib"),
	)

	mustOK(t, c,
		"FUNCTION", "FLUSH", "ASYNC",
	)

	mustDo(t, c,
		"FUNCTION", "LOAD", library,
		proto.String("flushlib"),
	)

	mustOK(t, c,
		"FUNCTION", "FLUSH", "SYNC",
	)

	mustDo(t, c,
		"FCALL", "missing", "0",
		proto.Error(msgNoFunctionFound),
	)

	mustDo(t, c,
		"FCALL",
		proto.Error(errWrongNumber("fcall")),
	)

	mustDo(t, c,
		"FCALL", "x", "-1",
		proto.Error(msgNoFunctionFound),
	)
}

func TestFcallRo(t *testing.T) {
	_, c := runWithClient(t)

	setterLib := `#!lua name=rwlib
redis.register_function('setv', function(keys, args)
  return redis.call('SET', keys[1], args[1])
end)
`

	getterLib := `#!lua name=rolib
redis.register_function('getv', function(keys, args)
  return redis.call('GET', keys[1])
end)
`

	mustDo(t, c,
		"FUNCTION", "LOAD", setterLib,
		proto.String("rwlib"),
	)
	mustDo(t, c,
		"FUNCTION", "LOAD", getterLib,
		proto.String("rolib"),
	)

	mustContain(t, c,
		"FCALL_RO", "setv", "1", "k1", "v1",
		"Write commands are not allowed in read-only scripts",
	)

	mustOK(t, c,
		"SET", "k1", "v1",
	)

	mustDo(t, c,
		"FCALL_RO", "getv", "1", "k1",
		proto.String("v1"),
	)
}
