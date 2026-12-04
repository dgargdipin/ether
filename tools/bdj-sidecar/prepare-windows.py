"""Apply Windows loader changes to the verified libbluray source."""

from pathlib import Path

path = Path("src/file/dl_win32.c")
source = path.read_text()
old = """    result = LoadLibraryExW(wname, NULL, flags);"""
new = """    /* Only absolute paths can use DLL_LOAD_DIR. Windows HotSpot also
     * imports runtime DLLs from JAVA_HOME/bin, registered by the host. */
    if (flags && wname[0] && wname[1] == ':') {
        flags |= LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_USER_DIRS;
    }
    result = LoadLibraryExW(wname, NULL, flags);"""
if source.count(old) != 1:
    raise SystemExit(f"Unexpected libbluray source: {path}")
path.write_text(source.replace(old, new))
