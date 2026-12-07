package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
)

var launchErrorCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type surfaceClientLaunch struct {
	*clientlaunch.Service
	app        *App
	experience frontend.Experience
}

func (a *App) frontendClientLaunch(protocol frontend.Protocol, exp frontend.Experience) frontend.ClientLaunch {
	if protocol != "vela" || a.pluginsRT == nil {
		return nil
	}
	return &surfaceClientLaunch{
		app: a, experience: exp,
		Service: &clientlaunch.Service{
			Root:   filepath.Join(a.opts.DataDir, "plugin-viewer-data"),
			Resume: a.pluginsRT.launchResume,
			Check: func(ctx context.Context, viewerID int64, item string) (clientlaunch.Access, error) {
				ref, stored, libID, err := a.launchItem(ctx, viewerID, item)
				if err != nil {
					return clientlaunch.Access{}, err
				}
				viewer, err := a.users.PolicyUser(ctx, viewerID)
				if err != nil || viewer == nil {
					return clientlaunch.Access{}, core.ErrNotFound
				}
				if _, err = exp.Item(ctx, frontend.ItemRequest{Viewer: viewer, Key: stored.Key}); err != nil {
					return clientlaunch.Access{}, err
				}
				lib, err := a.libraries.Get(ctx, libID)
				if err != nil {
					return clientlaunch.Access{}, err
				}
				return clientlaunch.Access{PluginID: ref.Plugin(), LibraryKey: lib.Key, Item: item}, nil
			},
			Open: a.openLaunchResource,
			OnLaunch: func(ctx context.Context, viewer int64, item, library string, at time.Time) {
				if err := a.pluginsRT.launchResume.RecordLaunch(viewer, item, library, at); err != nil {
					a.log.WarnContext(ctx, "record client launch activity", "error", err)
				}
			},
		},
	}
}

func (s *surfaceClientLaunch) Scoped(p string) bool {
	return strings.HasPrefix(p, clientlaunch.Prefix) || strings.HasPrefix(p, clientlaunch.CompanionPairPrefix)
}

func (a *App) launchItem(ctx context.Context, viewer int64, itemRef string) (core.ItemRef, core.KindItem, core.LibraryID, error) {
	ref, err := core.ParseItemRef(itemRef)
	if err != nil || a.pluginsRT == nil {
		return "", core.KindItem{}, 0, core.ErrNotFound
	}
	rec, err := a.pluginsRT.mgr.Get(ctx, ref.Plugin())
	if err != nil || !rec.Enabled || rec.Manifest.RuntimeKind() != "hosted" {
		return "", core.KindItem{}, 0, core.ErrNotFound
	}
	ref, item, lib, err := a.adapterItemAccess(ctx, ref.Plugin(), viewer, itemRef, nil)
	if err != nil {
		return "", core.KindItem{}, 0, err
	}
	kind, err := a.pluginsRT.pluginitems.GetKindByLibrary(ctx, lib)
	if err != nil {
		return "", core.KindItem{}, 0, err
	}
	level, _, ok := kind.Decl.Level(item.Level)
	if !ok || !level.Launchable || item.Unavailable != nil {
		return "", core.KindItem{}, 0, core.ErrNotFound
	}
	return ref, item, lib, nil
}

func (s *surfaceClientLaunch) Launch(ctx context.Context, viewer *frontend.Viewer, key frontend.RatingKey, titleID string, origin clientnet.RequestOrigin, request frontend.ClientLaunchRequest) (json.RawMessage, int, string, string) {
	if !key.IsPluginKey() || s.app.pluginsRT == nil {
		return nil, 409, "not_launchable", ""
	}
	item, _, err := s.app.pluginsRT.pluginitems.GetByKey(ctx, key)
	if err != nil {
		return nil, 404, "not_found", ""
	}
	ref, item, libID, err := s.app.launchItem(ctx, viewer.ID, item.Ref.String())
	if err != nil {
		return nil, 409, "not_launchable", ""
	}
	if request.Intent == frontend.LaunchPrefetch {
		ctx = plugins.WithLocalLaunchPrefetch(ctx)
	}
	resolve := map[string]any{"item": item, "clientLaunch": true, "titleId": titleID, "intent": request.Intent}
	var previous clientlaunch.PreviousAttempt
	retryTerminal := false
	if request.Retry != nil {
		var finish func(bool)
		var ok bool
		previous, finish, ok = s.BeginRetry(viewer.ID, request.DeviceID, ref.String(), titleID, request.Retry.Ticket, request.Retry.Reason)
		if !ok {
			return nil, http.StatusConflict, "invalid_launch_retry", "The previous attempt cannot be retried. Start again from the title."
		}
		defer func() { finish(retryTerminal) }()
		resolve["previousAttempt"] = previous
	}
	body, _ := json.Marshal(resolve)
	// Reuse the resolver preparation lane for a first-use runtime download.
	route := "/ether/v1/kinds/" + ref.Kind() + "/resolve"
	resp, err := s.app.pluginsRT.mgr.Call(ctx, ref.Plugin(), plugins.Request{Method: http.MethodPost, Path: route, Body: body})
	if resp.Status == 202 || resp.Status == 503 {
		return nil, 503, "preparing", ""
	}
	retryTerminal = true
	if err != nil || resp.Status != 200 {
		if code, message := resolveLaunchProblem(resp); err == nil && code != "" {
			return nil, http.StatusConflict, code, message
		}
		return nil, 409, "runtime_unavailable", ""
	}
	var reply struct {
		Launch clientlaunch.Plan `json:"launch"`
	}
	if json.Unmarshal(resp.Body, &reply) != nil {
		return nil, 409, "runtime_unavailable", ""
	}
	if request.Retry != nil {
		reply.Launch.NoReleaseQueue = true
		for _, resource := range reply.Launch.Resources {
			if resource.Release != nil && resource.Release.CandidateRef == previous.CandidateRef {
				return nil, http.StatusConflict, "no_alternate_source", "No other matching release was found."
			}
		}
	}
	if request.Intent == frontend.LaunchPrefetch {
		s.app.warmLaunchPlan(ctx, libID, item, &reply.Launch)
	} else {
		reply.Launch.PrefetchOnly = false
		reply.Launch.CacheOnly = false
	}
	desc, err := s.Issue(viewer.ID, ref.String(), titleID, reply.Launch, origin.BaseURL(""), origin.Scheme+"://"+origin.Host, request.ParentOrigin, request.DeviceID)
	if err != nil {
		return nil, 409, "runtime_unavailable", ""
	}
	return desc, 200, "", ""
}

// resolveLaunchProblem accepts only bounded, viewer-facing resolver errors.
func resolveLaunchProblem(resp plugins.Response) (string, string) {
	if resp.Status < 400 || resp.Status >= 500 || len(resp.Body) > 16<<10 {
		return "", ""
	}
	var problem struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(resp.Body, &problem) != nil || !launchErrorCode.MatchString(problem.Error.Code) {
		return "", ""
	}
	message := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, problem.Error.Message)), " ")
	const maxMessageRunes = 512
	runes := []rune(message)
	if len(runes) > maxMessageRunes {
		message = string(runes[:maxMessageRunes])
	}
	if message == "" {
		return "", ""
	}
	return problem.Error.Code, message
}

type readSeekBuffer struct{ *bytes.Reader }

func (readSeekBuffer) Close() error { return nil }

func launchBytes(body []byte, name, mime string) clientlaunch.Resource {
	return clientlaunch.Resource{
		Reader: readSeekBuffer{bytes.NewReader(body)}, Name: name, MIME: mime,
		Digest: fmt.Sprintf("%x", sha256.Sum256(body)),
	}
}

func (a *App) openLaunchResource(ctx context.Context, access clientlaunch.Access, plan clientlaunch.Plan, name string) (clientlaunch.Resource, error) {
	if asset, ok := strings.CutPrefix(name, "companion/"); ok && plan.Companion != nil {
		body, found := a.pluginsRT.mgr.PackageFile(ctx, access.PluginID, plan.Companion.Dir+"/"+asset)
		if !found {
			return clientlaunch.Resource{}, core.ErrNotFound
		}
		return launchBytes(body, asset, ""), nil
	}
	module, moduleAllowed := plan.Modules[strings.TrimPrefix(name, "player/")]
	moduleAllowed = moduleAllowed && strings.HasPrefix(name, "player/")
	if name == "player/script" || moduleAllowed || (plan.PadDir != "" && strings.HasPrefix(name, "pad/")) {
		packageName := plan.Script
		if moduleAllowed {
			packageName = module
		}
		if !moduleAllowed && name != "player/script" {
			packageName = plan.PadDir + "/" + path.Base(name)
		}
		body, ok := a.pluginsRT.mgr.PackageFile(ctx, access.PluginID, packageName)
		if !ok {
			return clientlaunch.Resource{}, core.ErrNotFound
		}
		return launchBytes(body, "player.js", "text/javascript; charset=utf-8"), nil
	}
	spec, ok := plan.Resources[name]
	if !ok {
		return clientlaunch.Resource{}, core.ErrNotFound
	}
	if spec.Text != "" && spec.MIME == "application/json" && json.Valid([]byte(spec.Text)) && len(spec.Text) <= 8192 {
		return launchBytes([]byte(spec.Text), path.Base(name), spec.MIME), nil
	}
	var file io.ReadSeekCloser
	var digest string
	var err error
	switch {
	case spec.Release != nil:
		blob, openErr := a.openMaterializedLaunchRelease(ctx, access, *spec.Release, plan.CacheOnly, plan.NoReleaseQueue)
		if openErr != nil {
			return clientlaunch.Resource{}, openErr
		}
		file = blob
	case spec.Ref != "" && spec.Path == "":
		if a.pluginsRT.blobcache == nil {
			return clientlaunch.Resource{}, core.ErrNotFound
		}
		digest, err = blobcache.ParseRef(spec.Ref)
		if err != nil {
			return clientlaunch.Resource{}, core.ErrNotFound
		}
		file, err = a.pluginsRT.blobcache.Namespace(access.LibraryKey, blobcache.Quota{}).Open(blobcache.Ref(spec.Ref))
	case spec.Path != "" && spec.Ref == "" && a.streamSources() != nil:
		local, openErr := a.streamSources().OpenGrantedFile(ctx, access.PluginID, spec.Path)
		if openErr != nil {
			return clientlaunch.Resource{}, openErr
		}
		info, statErr := local.Stat()
		if statErr != nil || spec.Size > 0 && (info.Size() != spec.Size || info.ModTime().Unix() != spec.Mtime) {
			local.Close()
			return clientlaunch.Resource{}, core.ErrNotFound
		}
		file = local
		if spec.Unzip {
			defer local.Close()
			file, err = a.openLaunchZIP(ctx, access.LibraryKey, local, info)
		}
	default:
		return clientlaunch.Resource{}, core.ErrNotFound
	}
	if err != nil {
		return clientlaunch.Resource{}, err
	}
	contentType := spec.MIME
	if contentType == "" {
		contentType = mime.TypeByExtension(path.Ext(name))
	}
	switch contentType {
	case "application/wasm", "application/zip", "application/json", "text/javascript", "text/css", "text/plain":
	default:
		contentType = "application/octet-stream"
	}
	return clientlaunch.Resource{Reader: file, MIME: contentType, Name: path.Base(spec.Name), Digest: digest}, nil
}

// openLaunchZIP accepts one regular member and materializes it in the existing
// library cache so clients can seek without decoding the archive again.
func (a *App) openLaunchZIP(ctx context.Context, libraryKey string, file *os.File, info os.FileInfo) (io.ReadSeekCloser, error) {
	const ceiling = 256 << 20
	if info.Size() > ceiling || a.pluginsRT.blobcache == nil {
		return nil, core.ErrNotFound
	}
	namespace := a.pluginsRT.blobcache.Namespace(libraryKey, blobcache.Quota{})
	key := fmt.Sprintf("client-launch-zip:%s:%d:%d", file.Name(), info.Size(), info.ModTime().UnixNano())
	if cached, ok := namespace.LookupKey(key); ok {
		if source, err := namespace.Open(cached); err == nil {
			return source, nil
		}
	}
	archive, err := zip.NewReader(file, info.Size())
	if err != nil || len(archive.File) > 128 {
		return nil, core.ErrNotFound
	}
	var member *zip.File
	for _, entry := range archive.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		if member != nil || !entry.Mode().IsRegular() || entry.Flags&1 != 0 ||
			!filepath.IsLocal(filepath.FromSlash(entry.Name)) || strings.Contains(entry.Name, "\\") ||
			entry.UncompressedSize64 == 0 || entry.UncompressedSize64 > ceiling || entry.CompressedSize64 == 0 ||
			entry.UncompressedSize64 > 1000*entry.CompressedSize64 {
			return nil, core.ErrNotFound
		}
		member = entry
	}
	if member == nil {
		return nil, core.ErrNotFound
	}
	reader, err := member.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	ref, err := namespace.Put(ctx, key, io.LimitReader(reader, int64(member.UncompressedSize64)+1), int64(member.UncompressedSize64))
	if err != nil {
		return nil, err
	}
	return namespace.Open(ref)
}
