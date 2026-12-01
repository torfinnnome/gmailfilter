package store

import (
	"database/sql/driver"
	"fmt"
	"regexp"
	"sync"

	"modernc.org/sqlite"
)

var funcRegistered bool

// patternCache memoises compiled rule patterns. The scalar function is invoked
// per row per query, so without this every message row would recompile the
// pattern. Entries are tiny and rules change rarely, so it is never evicted.
var patternCache sync.Map // pattern -> *regexp.Regexp

func cachedCompile(pattern string) (*regexp.Regexp, error) {
	if v, ok := patternCache.Load(pattern); ok {
		return v.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	patternCache.Store(pattern, re)
	return re, nil
}

// registerScalarFunctions installs gmailfilter_regexp(pattern, value) as a
// deterministic scalar function available to all connections opened by the
// driver after registration.
func registerScalarFunctions() error {
	if funcRegistered {
		return nil
	}
	err := sqlite.RegisterDeterministicScalarFunction("gmailfilter_regexp", 2,
		func(ctx *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			pat, _ := args[0].(string)
			val, ok := args[1].(string)
			if !ok {
				return int64(0), nil
			}
			re, err := cachedCompile(pat)
			if err != nil {
				return nil, fmt.Errorf("regexp %q: %w", pat, err)
			}
			if re.MatchString(val) {
				return int64(1), nil
			}
			return int64(0), nil
		})
	if err != nil {
		return err
	}
	funcRegistered = true
	return nil
}
