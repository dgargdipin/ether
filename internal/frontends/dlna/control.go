package dlna

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
)

type viewerKey struct{}

func (i *instance) serverName() string {
	if i.host.Config == nil {
		return frontend.AdvertisedName(nil)
	}
	return frontend.AdvertisedName(i.host.Config())
}
func (i *instance) uuid() string {
	return fmt.Sprintf("%s-%s-%s-%s-%s", i.id[:8], i.id[8:12], i.id[12:16], i.id[16:20], i.id[20:])
}

func writeXML(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/xml; charset=\"utf-8\"")
	_, _ = io.WriteString(w, xml.Header+body)
}
func escape(value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}
func (i *instance) description(w http.ResponseWriter, _ *http.Request) {
	var descriptions strings.Builder
	for _, svc := range services {
		base := "/dlna" + svc.path()
		descriptions.WriteString("<service><serviceType>" + svc.serviceType() + "</serviceType><serviceId>urn:upnp-org:serviceId:" + svc.name + "</serviceId><SCPDURL>" + base + "/description.xml</SCPDURL><controlURL>" + base + "/control</controlURL><eventSubURL></eventSubURL></service>")
	}
	writeXML(w, `<root xmlns="urn:schemas-upnp-org:device-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><device><deviceType>`+mediaServerType+`</deviceType><friendlyName>`+escape(i.serverName())+`</friendlyName><manufacturer>Ether</manufacturer><modelName>Ether</modelName><UDN>uuid:`+i.uuid()+`</UDN><serviceList>`+descriptions.String()+`</serviceList></device></root>`)
}

func action(r *http.Request) string {
	value := strings.Trim(r.Header.Get("SOAPAction"), `" `)
	_, name, ok := strings.Cut(value, "#")
	if !ok {
		return ""
	}
	return name
}
func soap(w http.ResponseWriter, service, name, body string) {
	writeXML(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:`+name+`Response xmlns:u="urn:schemas-upnp-org:service:`+service+`:1">`+body+`</u:`+name+`Response></s:Body></s:Envelope>`)
}
func soapError(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "text/xml; charset=\"utf-8\"")
	w.WriteHeader(500)
	description := map[int]string{401: "Invalid Action", 402: "Invalid Args", 501: "Action Failed", 701: "No Such Object", 708: "Unsupported or Invalid Search Criteria", 709: "Unsupported or Invalid Sort Criteria"}[code]
	_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code, description)
}

// The lazy URL chooses its file only when opened. The content-format
// wildcard describes that URL without overriding the file's HTTP MIME type.
const lazyFileProtocol = "http-get:*:*:*"

var sourceProtocols = [...]string{"http-get:*:video/x-matroska:*", "http-get:*:video/mp4:*", lazyFileProtocol}

func (i *instance) connectionControl(w http.ResponseWriter, r *http.Request) {
	switch action(r) {
	case "GetProtocolInfo":
		soap(w, "ConnectionManager", "GetProtocolInfo", `<Source>`+strings.Join(sourceProtocols[:], ",")+`</Source><Sink></Sink>`)
	case "GetCurrentConnectionIDs":
		soap(w, "ConnectionManager", "GetCurrentConnectionIDs", `<ConnectionIDs>0</ConnectionIDs>`)
	case "GetCurrentConnectionInfo":
		soap(w, "ConnectionManager", "GetCurrentConnectionInfo", `<RcsID>-1</RcsID><AVTransportID>-1</AVTransportID><ProtocolInfo></ProtocolInfo><PeerConnectionManager></PeerConnectionManager><PeerConnectionID>-1</PeerConnectionID><Direction>Output</Direction><Status>Unknown</Status>`)
	default:
		soapError(w, 401)
	}
}

type browseArgs struct {
	ObjectID       string `xml:"ObjectID"`
	ContainerID    string `xml:"ContainerID"`
	BrowseFlag     string `xml:"BrowseFlag"`
	SearchCriteria string `xml:"SearchCriteria"`
	SortCriteria   string `xml:"SortCriteria"`
	StartingIndex  int    `xml:"StartingIndex"`
	RequestedCount int    `xml:"RequestedCount"`
}

func parseArgs(r *http.Request, expected string) (browseArgs, error) {
	var args browseArgs
	decoder := xml.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return args, err
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == expected {
			if err = decoder.DecodeElement(&args, &start); err != nil {
				return args, err
			}
			return args, nil
		}
	}
	return args, fmt.Errorf("missing action")
}

type didlObject struct {
	XMLName     xml.Name
	ID          string        `xml:"id,attr"`
	ParentID    string        `xml:"parentID,attr"`
	Restricted  string        `xml:"restricted,attr"`
	Title       string        `xml:"dc:title"`
	Class       string        `xml:"upnp:class"`
	AlbumArtURI string        `xml:"upnp:albumArtURI,omitempty"`
	Resource    *didlResource `xml:"res,omitempty"`
}
type didlResource struct {
	ProtocolInfo string `xml:"protocolInfo,attr"`
	URL          string `xml:",chardata"`
}
type didl struct {
	XMLName xml.Name     `xml:"DIDL-Lite"`
	XMLNS   string       `xml:"xmlns,attr"`
	DC      string       `xml:"xmlns:dc,attr"`
	UPNP    string       `xml:"xmlns:upnp,attr"`
	Objects []didlObject `xml:",any"`
}

// UPnP exposes a single unsigned 32-bit generation. Fold changes to the
// host's freshness vector into that counter, shared by both SOAP actions.
func (i *instance) contentUpdateID() string {
	i.updateMu.Lock()
	defer i.updateMu.Unlock()
	if i.host.PageFreshness != nil {
		fresh := i.host.PageFreshness()
		if fresh != i.freshness {
			i.freshness = fresh
			i.updateID++
		}
	}
	return strconv.FormatUint(uint64(i.updateID), 10)
}

func (i *instance) contentControl(w http.ResponseWriter, r *http.Request) {
	name := action(r)
	switch name {
	case "GetSearchCapabilities":
		soap(w, "ContentDirectory", name, `<SearchCaps>dc:title</SearchCaps>`)
		return
	case "GetSortCapabilities":
		soap(w, "ContentDirectory", name, `<SortCaps></SortCaps>`)
		return
	case "GetSystemUpdateID":
		soap(w, "ContentDirectory", name, `<Id>`+i.contentUpdateID()+`</Id>`)
		return
	case "Browse", "Search":
	default:
		soapError(w, 401)
		return
	}
	args, err := parseArgs(r, name)
	if err != nil || args.StartingIndex < 0 || args.RequestedCount < 0 {
		soapError(w, 402)
		return
	}
	// SortCaps advertises no sortable properties, yet many TVs and players
	// send a SortCriteria (usually +dc:title) on every Browse and show an
	// empty folder on error 709. The criteria are ignored and the server's
	// own order is returned, as other media servers do.
	if args.RequestedCount == 0 || args.RequestedCount > 200 {
		args.RequestedCount = 200
	}
	viewer, _ := r.Context().Value(viewerKey{}).(*frontend.Viewer)
	if i.host.ClientIP == nil {
		soapError(w, 501)
		return
	}
	peer, ok := i.host.ClientIP(r)
	if !ok {
		soapError(w, 501)
		return
	}
	device := frontend.LANDevice(peer)
	id := args.ObjectID
	if name == "Search" {
		id = args.ContainerID
	}
	updateID := i.contentUpdateID()
	objects, total, err := i.browse(r, viewer, device, name, id, args)
	if err != nil {
		switch {
		case errors.Is(err, frontend.ErrNotFound), errors.Is(err, frontend.ErrUnauthorized):
			soapError(w, 701)
		case errors.Is(err, errBrowseFlag):
			soapError(w, 402)
		case errors.Is(err, errSearchCriteria):
			soapError(w, 708)
		case errors.Is(err, errSearchPending):
			w.Header().Set("Retry-After", "1")
			soapError(w, 501)
		default:
			soapError(w, 501)
		}
		return
	}
	i.addResources(r, viewer, device, peer, objects)
	document := didl{XMLNS: "urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/", DC: "http://purl.org/dc/elements/1.1/", UPNP: "urn:schemas-upnp-org:metadata-1-0/upnp/", Objects: objects}
	encoded, err := xml.Marshal(document)
	if err != nil {
		soapError(w, 501)
		return
	}
	body := `<Result>` + escape(string(encoded)) + `</Result><NumberReturned>` + strconv.Itoa(len(objects)) + `</NumberReturned><TotalMatches>` + strconv.Itoa(total) + `</TotalMatches><UpdateID>` + updateID + `</UpdateID>`
	soap(w, "ContentDirectory", name, body)
}

func (i *instance) addResources(r *http.Request, viewer *frontend.Viewer, device frontend.Device, peer netip.Addr, objects []didlObject) {
	if i.host.SurfaceURL == nil {
		return
	}
	ctx := frontend.WithClientIP(r.Context(), peer)
	base, err := i.host.SurfaceURL(ctx, r)
	if err != nil {
		return
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return
	}
	var profile frontend.CapabilityResult
	var profileOK bool
	if i.host.LANStreams != nil && i.host.Capabilities != nil {
		built, err := i.host.Capabilities.Build(ctx, frontend.CapabilityRequest{Viewer: viewer, Device: caps.DeviceInfo{Protocol: "dlna", ClientID: device.ID, Product: device.Product}, UserAgent: r.UserAgent()})
		if err == nil {
			profile = built
			profileOK = true
		}
	}
	for n := range objects {
		// Shows and seasons are containers; they carry their poster too.
		key, err := objectKey(objects[n].ID)
		if err != nil {
			continue
		}
		if art := i.posterFor(ctx, viewer, device, key); art.Tag != "" || art.Path != "" {
			version := art.Tag
			if version == "" {
				version = art.Path
			}
			artURL := *u
			artURL.Path = strings.TrimRight(u.Path, "/") + "/images/" + strconv.FormatInt(int64(key), 10)
			artURL.RawPath = ""
			artURL.RawQuery = "v=" + url.QueryEscape(version)
			objects[n].AlbumArtURI = artURL.String()
		}
		if !profileOK || objects[n].XMLName.Local != "item" {
			continue
		}
		path, err := i.host.LANStreams.IssueLAN(ctx, r, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: "dlna", Item: key, Caps: profile.Client, Intent: frontend.PlayIntent{Options: frontend.DecideOptions{DirectPlay: true}}})
		if err != nil || !validLANCapability(path) {
			continue
		}
		itemURL := *u
		itemURL.Path = strings.TrimRight(u.Path, "/") + path
		itemURL.RawPath = ""
		objects[n].Resource = &didlResource{ProtocolInfo: lazyFileProtocol, URL: itemURL.String()}
	}
}

func validLANCapability(path string) bool {
	rest, ok := strings.CutPrefix(path, "/sessions/lazy/")
	if !ok {
		return false
	}
	token, ok := strings.CutSuffix(rest, "/file")
	if !ok || token == "" || len(token) > 128 {
		return false
	}
	for _, r := range token {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
