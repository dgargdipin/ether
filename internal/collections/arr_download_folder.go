package collections

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

const arrDownloadResponseLimit = 2 << 20

// FindArrCompletedFolder proves visibility using a uniquely named file that
// exists only in Ether's completed folder. Hints only affect where we look.
func FindArrCompletedFolder(ctx context.Context, row config.ArrIntegration, local, previous, probe string) string {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	seen := map[string]bool{}
	visible := func(folder string) bool {
		if !arrAbsolutePath(folder) || seen[folder] || ctx.Err() != nil || len(seen) >= 36 {
			return false
		}
		seen[folder] = true
		var listing struct {
			Files []struct{ Name, Path string }
		}
		query := url.Values{"path": {folder}, "includeFiles": {"true"}, "allowFoldersWithoutTrailingSlashes": {"true"}}
		if !readArrDownloadResource(ctx, row, "filesystem?"+query.Encode(), &listing) {
			return false
		}
		for _, file := range listing.Files {
			if file.Path != "" {
				if arrCleanPath(file.Path) == arrCleanPath(arrJoin(folder, probe)) {
					return true
				}
			} else if file.Name == probe {
				return true
			}
		}
		return false
	}

	if override := row.DownloadClient.RemotePath; override != "" {
		for _, candidate := range []string{arrJoin(override, row.ID), override} {
			if visible(candidate) {
				return candidate
			}
		}
		return ""
	}
	for _, candidate := range []string{local, previous} {
		if visible(candidate) {
			return candidate
		}
	}

	parentName := filepath.Base(filepath.Dir(local))
	var roots []struct{ Path string }
	var mappings []struct{ LocalPath string }
	var clients []ArrDownloadClient
	readArrDownloadResource(ctx, row, "rootfolder", &roots)
	readArrDownloadResource(ctx, row, "downloadclient", &clients)
	readArrDownloadResource(ctx, row, "remotepathmapping", &mappings)
	var hints []string
	for _, mapping := range mappings {
		hints = append(hints, mapping.LocalPath)
	}
	for _, client := range clients {
		for _, f := range client.Fields {
			switch strings.ToLower(f.Name) {
			case "downloadpath", "downloadfolder", "downloaddir", "downloadlocation", "downloaddirectory", "destination", "destdir", "completedfolder", "completedpath", "completeddownloadfolder", "savepath":
				if v, ok := f.Value.(string); ok {
					hints = append(hints, v)
				}
			}
		}
	}
	for _, hint := range hints {
		if !arrAbsolutePath(hint) {
			continue
		}
		for _, candidate := range []string{arrJoin(hint, parentName, row.ID), arrJoin(hint, "ether", row.ID), arrJoin(hint, row.ID), hint} {
			if visible(candidate) {
				return candidate
			}
		}
	}

	for _, mount := range []string{"/downloads", "/data/downloads", "/data", "/mnt/downloads", "/mnt", "/completed"} {
		for _, candidate := range []string{arrJoin(mount, parentName, row.ID), arrJoin(mount, "ether", row.ID), arrJoin(mount, row.ID), arrJoin(mount, "ether"), mount} {
			if visible(candidate) {
				return candidate
			}
		}
		// Leave room to probe a nonstandard mount inferred from a library root.
		if len(seen) >= 24 {
			break
		}
	}
	for _, root := range roots {
		if !arrAbsolutePath(root.Path) {
			continue
		}
		parent := arrPathDir(root.Path)
		for _, candidate := range []string{
			arrJoin(parent, parentName, row.ID), arrJoin(parent, "downloads", parentName, row.ID), arrJoin(parent, "downloads", "ether", row.ID),
			arrJoin(parent, "downloads", row.ID), arrJoin(parent, "downloads", "ether"),
		} {
			if visible(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func readArrDownloadResource(ctx context.Context, row config.ArrIntegration, resource string, out any) bool {
	data, err := arrRequest(ctx, row, http.MethodGet, row.URL+"/api/v3/"+resource, nil, arrDownloadResponseLimit)
	return err == nil && json.Unmarshal(data, out) == nil
}

func arrAbsolutePath(p string) bool {
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) ||
		len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func arrCleanPath(p string) string {
	windows := strings.HasPrefix(p, `\\`) || len(p) >= 2 && p[1] == ':'
	p = path.Clean(strings.ReplaceAll(p, `\`, "/"))
	if windows {
		return strings.ToLower(p)
	}
	return p
}

func arrPathDir(p string) string {
	i := strings.LastIndexAny(strings.TrimRight(p, `/\`), `/\`)
	if i < 0 {
		return p
	}
	return p[:i+1]
}

func arrJoin(p string, segments ...string) string {
	if strings.Contains(p, `\`) {
		return strings.TrimRight(p, `/\`) + `\` + strings.Join(segments, `\`)
	}
	return strings.TrimRight(p, "/") + "/" + strings.Join(segments, "/")
}
