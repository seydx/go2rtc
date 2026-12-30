package onvif

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/rtsp"
	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/onvif"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/stretchr/testify/require"
)

var names = []string{
	"camera",
	"Front Door",
	"nest_enterprises%2Fproject%2Fdevices%2Fdevice-camera",
	"camera_FD%3A53", // Home Assistant
	"garage/main",
	"Tom & Jerry",
	"x<y>",
	`say "hi"`,
	"100%",
	"what?",
}

func useStreams(t *testing.T) {
	port := rtsp.Port
	rtsp.Port = "8554"
	t.Cleanup(func() { rtsp.Port = port })

	for _, name := range names {
		_, err := streams.New(name)
		require.NoError(t, err)
		t.Cleanup(func() { streams.Delete(name) })
	}
}

// request sends an operation of the media service to the ONVIF server
func request(t *testing.T, operation, body string) []byte {
	t.Helper()
	return requestHost(t, "192.168.1.2:1984", operation, body)
}

func requestHost(t *testing.T, host, operation, body string) []byte {
	t.Helper()
	req := httptest.NewRequest("POST", "/onvif/media_service", strings.NewReader(
		`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>`+
			`<trt:`+operation+` xmlns:trt="http://www.onvif.org/ver10/media/wsdl">`+body+`</trt:`+operation+`>`+
			`</s:Body></s:Envelope>`,
	))
	req.Host = host
	w := httptest.NewRecorder()
	device{}.service(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	return w.Body.Bytes()
}

// response is a response read the way a client reads it: the token attributes
// and the texts of its elements, by element name. Invalid XML fails the test.
type response struct {
	tokens, texts map[string][]string
}

func parse(t *testing.T, b []byte) response {
	t.Helper()
	res := response{tokens: map[string][]string{}, texts: map[string][]string{}}
	var stack []string
	var text strings.Builder
	d := xml.NewDecoder(bytes.NewReader(b))
	for {
		token, err := d.Token()
		if err == io.EOF {
			return res
		}
		require.NoError(t, err, "%s", b)
		switch token := token.(type) {
		case xml.StartElement:
			stack = append(stack, token.Name.Local)
			text.Reset()
			for _, attr := range token.Attr {
				if attr.Name.Local == "token" {
					res.tokens[token.Name.Local] = append(res.tokens[token.Name.Local], attr.Value)
				}
			}
		case xml.CharData:
			text.Write(token)
		case xml.EndElement:
			if s := strings.TrimSpace(text.String()); s != "" {
				res.texts[stack[len(stack)-1]] = append(res.texts[stack[len(stack)-1]], s)
			}
			text.Reset()
			stack = stack[:len(stack)-1]
		}
	}
}

// A stream name is any text, the ONVIF server put it into its XML as it was.
// A single name with & or < made the profiles of all streams invalid XML: the
// client saw no camera at all.
func TestProfilesOfAnyName(t *testing.T) {
	useStreams(t)

	res := parse(t, request(t, "GetProfiles", ""))
	require.ElementsMatch(t, names, res.tokens["Profiles"])
	require.ElementsMatch(t, names, res.tokens["VideoSourceConfiguration"])
	require.ElementsMatch(t, names, res.texts["SourceToken"])

	res = parse(t, request(t, "GetVideoSources", ""))
	require.ElementsMatch(t, names, res.tokens["VideoSources"])

	res = parse(t, request(t, "GetVideoSourceConfigurations", ""))
	require.ElementsMatch(t, names, res.tokens["Configurations"])
}

// Clients take the cameras by their position in the list: Dahua maps its
// channels by it, UniFi Protect its streams at adoption. The list came from a
// map, in another order with every request.
func TestProfilesInStableOrder(t *testing.T) {
	useStreams(t)

	want := slices.Sorted(slices.Values(names))
	for range 20 {
		require.Equal(t, want, parse(t, request(t, "GetProfiles", "")).tokens["Profiles"])
		require.Equal(t, want, parse(t, request(t, "GetVideoSources", "")).tokens["VideoSources"])
		require.Equal(t, want, parse(t, request(t, "GetVideoSourceConfigurations", "")).tokens["Configurations"])
	}
}

// The client sends the token back, escaped for XML. The URIs of the stream
// had it as it was: a name with %2F, a space or another reserved character
// asked the RTSP server for a stream of another name, or broke the URI.
func TestURIsOfAnyName(t *testing.T) {
	useStreams(t)

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			token := html.EscapeString(name)

			res := parse(t, request(t, "GetProfile", "<trt:ProfileToken>"+token+"</trt:ProfileToken>"))
			require.Equal(t, []string{name}, res.tokens["Profile"])

			res = parse(t, request(t, "GetVideoSourceConfiguration", "<trt:ConfigurationToken>"+token+"</trt:ConfigurationToken>"))
			require.Equal(t, []string{name}, res.tokens["Configuration"])

			res = parse(t, request(t, "GetStreamUri", "<trt:ProfileToken>"+token+"</trt:ProfileToken>"))
			require.Len(t, res.texts["Uri"], 1)
			uri := res.texts["Uri"][0]
			require.True(t, strings.HasPrefix(uri, "rtsp://192.168.1.2:8554/"), uri)

			// what the RTSP server reads from the request of the client
			req, err := tcp.ReadRequest(bufio.NewReader(strings.NewReader("DESCRIBE " + uri + " RTSP/1.0\r\nCSeq: 1\r\n\r\n")))
			require.NoError(t, err)
			require.Equal(t, name, req.URL.Path[1:])

			res = parse(t, request(t, "GetSnapshotUri", "<trt:ProfileToken>"+token+"</trt:ProfileToken>"))
			require.Len(t, res.texts["Uri"], 1)
			u, err := url.Parse(res.texts["Uri"][0])
			require.NoError(t, err)
			require.Equal(t, "http://192.168.1.2:1984/onvif/snapshot", u.Scheme+"://"+u.Host+u.Path)
			require.Equal(t, name, u.Query().Get("src"))
		})
	}
}

// The URIs have the host the client asked for, which is any text too.
func TestURIsOfAnyHost(t *testing.T) {
	useStreams(t)

	res := parse(t, requestHost(t, "cam&era:1984", "GetStreamUri", "<trt:ProfileToken>camera</trt:ProfileToken>"))
	require.Equal(t, []string{"rtsp://cam&era:8554/camera"}, res.texts["Uri"])

	res = parse(t, requestHost(t, "cam&era:1984", "GetSnapshotUri", "<trt:ProfileToken>camera</trt:ProfileToken>"))
	require.Equal(t, []string{"http://cam&era:1984/onvif/snapshot?src=camera"}, res.texts["Uri"])
}

// The ONVIF server has its own plain HTTP listener: the addresses it hands out
// are http, also when the API runs on HTTPS.
func TestAddressesAreHTTP(t *testing.T) {
	useStreams(t)

	https := api.IsHTTPS
	api.IsHTTPS = true
	t.Cleanup(func() { api.IsHTTPS = https })

	for _, operation := range []string{"GetCapabilities", "GetServices"} {
		res := parse(t, requestHost(t, "192.168.1.2:8899", operation, ""))
		require.NotEmpty(t, res.texts["XAddr"])
		for _, addr := range res.texts["XAddr"] {
			require.True(t, strings.HasPrefix(addr, "http://192.168.1.2:8899/onvif/"), addr)
		}
	}

	res := parse(t, requestHost(t, "192.168.1.2:8899", "GetSnapshotUri", "<trt:ProfileToken>camera</trt:ProfileToken>"))
	require.Equal(t, []string{"http://192.168.1.2:8899/onvif/snapshot?src=camera"}, res.texts["Uri"])
}

var initOnce sync.Once

// serveOnvif starts the ONVIF server on a listener of its own
func serveOnvif(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		serve(ln, device{})
		close(done)
	}()
	// the server is gone before the next test
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

func get(t *testing.T, uri string) int {
	t.Helper()
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(uri)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode
}

// A client finds everything on the listener of the ONVIF server: it follows
// the service addresses and the URIs it gets there. The API is not on it.
func TestOwnListener(t *testing.T) {
	useStreams(t)
	addr := serveOnvif(t)

	post := func(uri, operation, body string) []byte {
		res, err := http.Post(uri, "application/soap+xml", strings.NewReader(
			`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>`+
				`<trt:`+operation+` xmlns:trt="http://www.onvif.org/ver10/media/wsdl">`+body+`</trt:`+operation+`>`+
				`</s:Body></s:Envelope>`,
		))
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return b
	}

	res := parse(t, post("http://"+addr+"/onvif/device_service", "GetServices", ""))
	media := "http://" + addr + "/onvif/media_service"
	require.Contains(t, res.texts["XAddr"], media)

	res = parse(t, post(media, "GetSnapshotUri", "<trt:ProfileToken>Front Door</trt:ProfileToken>"))
	require.Equal(t, []string{"http://" + addr + "/onvif/snapshot?src=Front+Door"}, res.texts["Uri"])

	// the snapshot handler answers: without a source no frame, but 200 (the
	// device service would refuse a GET with 400, an unknown stream is 404)
	require.Equal(t, http.StatusOK, get(t, res.texts["Uri"][0]))
}

// requestService sends an action of a service, by its namespace
func requestService(t *testing.T, namespace, operation string) *httptest.ResponseRecorder {
	t.Helper()
	action := `<ns0:` + operation + ` xmlns:ns0="` + namespace + `"/>`
	if namespace == "" {
		action = `<` + operation + `/>`
	}
	req := httptest.NewRequest("POST", "/onvif/device_service", strings.NewReader(
		`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>`+
			action+`</s:Body></s:Envelope>`,
	))
	req.Host = "192.168.1.2:1984"
	w := httptest.NewRecorder()
	device{}.service(w, req)
	return w
}

// answer is the action of a response with the elements in its Capabilities
type answer struct {
	namespace, action string
	capabilities      []string
}

func readAnswer(t *testing.T, b []byte) answer {
	t.Helper()
	var a answer
	d := xml.NewDecoder(bytes.NewReader(b))
	var depth int
	for {
		token, err := d.Token()
		if err == io.EOF {
			return a
		}
		require.NoError(t, err, "%s", b)
		switch token := token.(type) {
		case xml.StartElement:
			depth++
			switch depth {
			case 3: // Envelope > Body > the action
				a.namespace, a.action = token.Name.Space, token.Name.Local
			case 5: // > Capabilities > its elements
				a.capabilities = append(a.capabilities, token.Name.Local)
			}
		case xml.EndElement:
			depth--
		}
	}
}

// GetServiceCapabilities of the device service got the answer of the media
// service: a client read no device capabilities from it. The media answer
// lacked its required ProfileCapabilities, a strict client read none either.
func TestServiceCapabilitiesOfEachService(t *testing.T) {
	const imaging = "http://www.onvif.org/ver20/imaging/wsdl"

	w := requestService(t, onvif.DeviceNamespace, "GetServiceCapabilities")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, answer{onvif.DeviceNamespace, "GetServiceCapabilitiesResponse", []string{"Network", "Security", "System"}}, readAnswer(t, w.Body.Bytes()))

	media := answer{onvif.MediaNamespace, "GetServiceCapabilitiesResponse", []string{"ProfileCapabilities", "StreamingCapabilities"}}
	w = requestService(t, onvif.MediaNamespace, "GetServiceCapabilities")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, media, readAnswer(t, w.Body.Bytes()))

	// without a namespace, the answer it always got
	w = requestService(t, "", "GetServiceCapabilities")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, media, readAnswer(t, w.Body.Bytes()))

	// a service the server doesn't have
	w = requestService(t, imaging, "GetServiceCapabilities")
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Equal(t, "Fault", readAnswer(t, w.Body.Bytes()).action)
}

// An action the server doesn't have got "unsupported operation" as plain
// text, no XML: a client failed to read it ("empty document") instead of
// seeing the fault the ONVIF core spec names for it. Restarting go2rtc is not
// up to an ONVIF client either, the ONVIF server has no login: anyone who
// reached it stopped every stream and recording.
func TestUnsupportedActions(t *testing.T) {
	for _, operation := range []string{"GetUsers", "SystemReboot", "CreateUsers"} {
		w := requestService(t, onvif.DeviceNamespace, operation)
		require.Equal(t, http.StatusInternalServerError, w.Code, operation)
		require.Equal(t, "application/soap+xml; charset=utf-8", w.Header().Get("Content-Type"), operation)

		var fault struct {
			Code    string `xml:"Body>Fault>Code>Value"`
			Subcode string `xml:"Body>Fault>Code>Subcode>Value"`
		}
		require.NoError(t, xml.Unmarshal(w.Body.Bytes(), &fault), "%s", w.Body.Bytes())
		require.Equal(t, "s:Receiver", fault.Code, operation)
		require.Equal(t, "ter:ActionNotSupported", fault.Subcode, operation)
	}
}

// The ONVIF server is no longer on the API: there it was reachable wherever
// the API was, with all of the API next to it. The client discovery stays.
func TestNotOnAPI(t *testing.T) {
	initOnce.Do(Init) // without onvif.listen in the config, the API routes register once

	route := func(path string) string {
		_, pattern := http.DefaultServeMux.Handler(httptest.NewRequest("POST", path, nil))
		return pattern
	}
	require.Empty(t, route("/onvif/device_service"))
	require.Empty(t, route("/onvif/media_service"))
	require.Equal(t, "/api/onvif", route("/api/onvif"))
}

// The snapshot URI serves the streams of the config only. For any other src
// the snapshot handler creates a stream with it as source, and the ONVIF port
// has no login: anyone who reaches it could have go2rtc dial anything.
func TestSnapshotOfUnknownSource(t *testing.T) {
	streams.HandleFunc("zzonvif", func(string) (core.Producer, error) {
		return nil, errors.New("test source")
	})
	addr := serveOnvif(t)

	const src = "zzonvif:camera"
	t.Cleanup(func() { streams.Delete(src) })

	require.Equal(t, http.StatusNotFound, get(t, "http://"+addr+snapshotPath+"?src="+url.QueryEscape(src)))
	require.Nil(t, streams.Get(src), "a stream from the src")
}

// camera.ui turns the ONVIF server on, moves it to another port and turns it
// off with a saved config, without a restart of go2rtc
func TestListenerOfSavedConfig(t *testing.T) {
	localDiscovery(t)
	t.Cleanup(func() { reloadConfig([]byte("streams: {}\n")) })

	first, second := freeAddress(t), freeAddress(t)

	reloadConfig([]byte("onvif:\n  listen: " + first + "\n"))
	require.Equal(t, http.StatusNotFound, get(t, "http://"+first+snapshotPath))

	reloadConfig([]byte("onvif:\n  listen: " + second + "\n"))
	require.Equal(t, http.StatusNotFound, get(t, "http://"+second+snapshotPath))
	_, err := net.Dial("tcp", first)
	require.Error(t, err)

	reloadConfig([]byte("streams: {}\n"))
	_, err = net.Dial("tcp", second)
	require.Error(t, err)
}

// the stream uri is whatever the device answers
func TestStreamOnvifTakesOnlyDeviceURIs(t *testing.T) {
	for _, uri := range []string{"rtsp://192.0.2.10/live", "rtsps://192.0.2.10/live", "http://192.0.2.10/live.jpg", "https://192.0.2.10/live.jpg"} {
		require.True(t, isDeviceURI(uri), uri)
	}
	for _, uri := range []string{"ffmpeg:rtsp://192.0.2.10/live", "ffmpeg://192.0.2.10/live", "exec:ls", "echo:x", "file:///etc/passwd", "rtsp:/live", "/live", ""} {
		require.False(t, isDeviceURI(uri), uri)
	}

	camera := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<Profiles token="a"/><Uri>ffmpeg:rtsp://192.0.2.10/live</Uri>`)
	}))
	defer camera.Close()

	_, err := streamOnvif("onvif://" + strings.TrimPrefix(camera.URL, "http://") + "#raw=-y")
	require.EqualError(t, err, "onvif: wrong stream uri")
}
