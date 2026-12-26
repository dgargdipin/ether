package store

import (
	"fmt"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

var nativePCache, privatePCacheMethods sqlite3.Tsqlite3_pcache_methods2

// configureSQLiteRuntime runs before any SQLite connection is opened. A
// private URI cache alone cannot avoid pcache1's global LRU in builds with
// SQLITE_ENABLE_MEMORY_MANAGEMENT, so install a private LRU for each cache.
func configureSQLiteRuntime() {
	tls := libc.NewTLS()
	defer tls.Close()
	args := tls.Alloc(16)
	defer tls.Free(16)

	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_MEMSTATUS, int32(0))
	// SQLite allocates and owns this lookaside buffer on each connection.
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_LOOKASIDE, int32(1200), int32(128))

	// The pager still uses the native cache allocator for scratch space,
	// including during statement execution. Initialize its mutexes even
	// though all page fetches and evictions go through the private cache.
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_GETPCACHE2, uintptr(unsafe.Pointer(&nativePCache)))
	privatePCacheMethods = sqlite3.Tsqlite3_pcache_methods2{
		FiVersion:   1,
		FxInit:      sqliteCallback(initSQLitePCache),
		FxShutdown:  sqliteCallback(shutdownSQLitePCache),
		FxCreate:    sqliteCallback(createSQLitePCache),
		FxCachesize: sqliteCallback(sizeSQLitePCache),
		FxPagecount: sqliteCallback(countSQLitePCache),
		FxFetch:     sqliteCallback(fetchSQLitePCache),
		FxUnpin:     sqliteCallback(unpinSQLitePCache),
		FxRekey:     sqliteCallback(rekeySQLitePCache),
		FxTruncate:  sqliteCallback(truncateSQLitePCache),
		FxDestroy:   sqliteCallback(destroySQLitePCache),
		FxShrink:    sqliteCallback(shrinkSQLitePCache),
	}
	setSQLiteConfig(tls, args, sqlite3.SQLITE_CONFIG_PCACHE2, uintptr(unsafe.Pointer(&privatePCacheMethods)))
}

// ccgo takes the function-value pointer of a top-level Go function.
// Closures and method values cannot be used here.
func sqliteCallback[F any](fn F) uintptr {
	return *(*uintptr)(unsafe.Pointer(&struct{ fn F }{fn}))
}

func setSQLiteConfig(tls *libc.TLS, args uintptr, op int32, values ...any) {
	if rc := sqlite3.Xsqlite3_config(tls, op, libc.VaList(args, values...)); rc != sqlite3.SQLITE_OK {
		panic(fmt.Sprintf("configure SQLite option %d: result %d", op, rc))
	}
}

func initSQLitePCache(tls *libc.TLS, _ uintptr) int32 {
	init := *(*func(*libc.TLS, uintptr) int32)(unsafe.Pointer(&struct{ pc uintptr }{nativePCache.FxInit}))
	return init(tls, nativePCache.FpArg)
}

func shutdownSQLitePCache(tls *libc.TLS, _ uintptr) {
	if nativePCache.FxShutdown != 0 {
		shutdown := *(*func(*libc.TLS, uintptr))(unsafe.Pointer(&struct{ pc uintptr }{nativePCache.FxShutdown}))
		shutdown(tls, nativePCache.FpArg)
	}
}
