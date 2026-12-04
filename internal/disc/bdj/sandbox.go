package bdj

import "path/filepath"

func environment(bundle, temp string) map[string]string {
	return map[string]string{
		"ETHER_BDJ_FONTS":           filepath.Join(bundle, "fonts"),
		"JAVA_HOME":                 filepath.Join(bundle, "jre"),
		"LIBBLURAY_CP":              filepath.Join(bundle, "jars", "libbluray-j2se-1.3.4.jar"),
		"HOME":                      temp,
		"TMPDIR":                    temp,
		"XDG_CACHE_HOME":            temp,
		"XDG_DATA_HOME":             temp,
		"LIBBLURAY_CACHE_ROOT":      filepath.Join(temp, "buda") + "/",
		"LIBBLURAY_PERSISTENT_ROOT": filepath.Join(temp, "persistent") + "/",
		"LC_ALL":                    "C.UTF-8",
	}
}
