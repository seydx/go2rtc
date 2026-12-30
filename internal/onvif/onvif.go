package onvif

import (
	"errors"
	"html"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/mjpeg"
	"github.com/AlexxIT/go2rtc/internal/rtsp"
	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/onvif"
	"github.com/AlexxIT/go2rtc/pkg/xnet"
	"github.com/rs/zerolog"
)

func Init() {
	var cfg config

	app.LoadConfig(&cfg)

	log = app.GetLogger("onvif")

	streams.HandleFunc("onvif", streamOnvif)

	// ONVIF client autodiscovery
	api.HandleFunc("api/onvif", apiOnvif)

	// ONVIF server: plain HTTP on a listener of its own, off without one. On
	// the API it was wherever the API was, and the API came along with it.
	apply(&cfg)

	api.OnConfigSave(reloadConfig)
}

var log zerolog.Logger

const snapshotPath = "/onvif/snapshot"

type config struct {
	Mod struct {
		Listen       string         `yaml:"listen"`
		Manufacturer string         `yaml:"manufacturer"`
		VideoSources []sourceConfig `yaml:"video_sources"`
	} `yaml:"onvif"`
}

func apply(cfg *config) {
	setManufacturer(cfg.Mod.Manufacturer)
	setSourceConfigs(cfg.Mod.VideoSources)
	listen(cfg.Mod.Listen)
	listenSources(configs())
	discover(len(listeners()) > 0)
}

// listener is the one of the device of all sources
var listener xnet.Listener

func listen(address string) {
	ln, err := listener.Listen(address)
	if err != nil {
		log.Error().Err(err).Msg("[onvif] listen")
		return
	}
	if ln == nil {
		return
	}

	log.Info().Str("addr", address).Msg("[onvif] listen")

	go serve(ln, device{})
}

// sourceListeners are the ones of the sources with a device of their own, by
// address: a device serves the source with its address of the moment
var sourceListeners = map[string]net.Listener{}
var sourceListenersMu sync.Mutex

func listenSources(list []sourceConfig) {
	addresses := map[string]bool{}
	for _, cfg := range list {
		if cfg.Listen != "" {
			addresses[cfg.Listen] = true
		}
	}

	sourceListenersMu.Lock()
	defer sourceListenersMu.Unlock()

	// closed first, a source may take the address another one left
	for address, ln := range sourceListeners {
		if !addresses[address] {
			_ = ln.Close()
			delete(sourceListeners, address)
		}
	}
	for address := range addresses {
		if sourceListeners[address] != nil {
			continue
		}
		ln, err := net.Listen("tcp", address)
		if err != nil {
			log.Error().Err(err).Str("addr", address).Msg("[onvif] listen")
			continue
		}
		log.Info().Str("addr", address).Msg("[onvif] listen")
		sourceListeners[address] = ln
		go serve(ln, device{listen: address})
	}
}

// listeners are the open ones with their devices, the one of all sources first
func listeners() (list []deviceListener) {
	if addr := listener.Addr(); addr != nil {
		list = append(list, deviceListener{addr: addr})
	}

	sourceListenersMu.Lock()
	defer sourceListenersMu.Unlock()

	addresses := slices.Sorted(maps.Keys(sourceListeners))
	for _, address := range addresses {
		list = append(list, deviceListener{device: device{listen: address}, addr: sourceListeners[address].Addr()})
	}
	return
}

type deviceListener struct {
	device device
	addr   net.Addr
}

func serve(ln net.Listener, d device) {
	mux := http.NewServeMux()
	mux.HandleFunc("/onvif/", d.service) // the services on all suburls
	mux.HandleFunc(snapshotPath, d.snapshot)

	server := http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := server.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Error().Err(err).Msg("[onvif] serve")
	}
}

// snapshot serves the snapshot URIs of the profiles of the device only: for
// any other src the snapshot handler creates a stream with it as source, and
// the ONVIF port has no login
func (d device) snapshot(w http.ResponseWriter, r *http.Request) {
	if !isProfile(d.sources(), r.URL.Query().Get("src")) {
		http.Error(w, api.StreamNotFound, http.StatusNotFound)
		return
	}
	mjpeg.HandlerKeyframe(w, r)
}

func streamOnvif(rawURL string) (core.Producer, error) {
	client, err := onvif.NewClient(rawURL)
	if err != nil {
		return nil, err
	}

	uri, err := client.GetURI()
	if err != nil {
		return nil, err
	}

	// the device answers with any text, other schemes run commands or read files
	if !isDeviceURI(uri) {
		return nil, errors.New("onvif: wrong stream uri")
	}

	// Forward query params from the onvif:// URL to the resolved RTSP URL,
	// except onvif-specific keys (subtype/snapshot/timeout) that are only used
	// for SOAP discovery. This lets users pass things like `transport=udp` to
	// work around camera firmware bugs in TCP-interleaved mode.
	if u, err := url.Parse(onvif.SanitizeQuery(rawURL)); err == nil {
		extra := u.Query()
		extra.Del("subtype")
		extra.Del("snapshot")
		extra.Del("timeout")
		if encoded := extra.Encode(); encoded != "" {
			if strings.Contains(uri, "?") {
				uri += "&" + encoded
			} else {
				uri += "?" + encoded
			}
		}
	}

	// Append hash-based arguments to the retrieved URI
	if i := strings.IndexByte(rawURL, '#'); i > 0 {
		uri += rawURL[i:]
	}

	log.Debug().Msgf("[onvif] new uri=%s", uri)

	if err = streams.Validate(uri); err != nil {
		return nil, err
	}

	return streams.GetProducer(uri)
}

func isDeviceURI(uri string) bool {
	u, err := url.Parse(uri)
	return err == nil && u.Host != "" && slices.Contains([]string{"rtsp", "rtsps", "http", "https"}, u.Scheme)
}

func (d device) service(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	operation := onvif.GetRequestAction(b)
	if operation == "" {
		http.Error(w, "malformed request body", http.StatusBadRequest)
		return
	}

	log.Trace().Msgf("[onvif] server request %s %s:\n%s", r.Method, r.RequestURI, b)

	const protocol = "http" // the listener of the ONVIF server has no TLS

	sources := d.sources()

	switch operation {
	case onvif.ServiceGetServiceCapabilities: // important for Hass: SnapshotUri of the media service
		switch onvif.GetRequestNamespace(b) {
		case onvif.DeviceNamespace:
			b = onvif.DeviceServiceCapabilitiesResponse()
		case onvif.MediaNamespace, "":
			b = onvif.MediaServiceCapabilitiesResponse()
		default: // a service the server doesn't have
			notSupported(w, operation)
			return
		}

	case onvif.DeviceGetNetworkInterfaces: // important for Hass and UniFi Protect: the MAC
		b = onvif.GetNetworkInterfacesResponse(d.identity(r.Host).mac)

	case onvif.DeviceGetScopes:
		b = onvif.GetScopesResponse(d.identity(r.Host).scopes)

	case onvif.DeviceGetSystemDateAndTime, // important for Hass
		onvif.DeviceSetSystemDateAndTime, // return just OK
		onvif.DeviceGetDiscoveryMode,
		onvif.DeviceGetDNS,
		onvif.DeviceGetHostname,
		onvif.DeviceGetNetworkDefaultGateway,
		onvif.DeviceGetNetworkProtocols,
		onvif.DeviceGetNTP,
		onvif.MediaGetAudioEncoderConfigurations,
		onvif.MediaGetAudioSources,
		onvif.MediaGetAudioSourceConfigurations:
		b = onvif.StaticResponse(operation)

	case onvif.DeviceGetCapabilities:
		// important for Hass: Media section
		b = onvif.GetCapabilitiesResponse(protocol, r.Host)

	case onvif.DeviceGetServices:
		b = onvif.GetServicesResponse(protocol, r.Host)

	case onvif.DeviceGetDeviceInformation:
		// important for Hass: SerialNumber (unique server ID)
		id := d.identity(r.Host)
		b = onvif.GetDeviceInformationResponse(getManufacturer(), id.model, app.Version, id.serial)

	case onvif.MediaGetVideoSources:
		b = onvif.GetVideoSourcesResponse(describe(sources))

	case onvif.MediaGetProfiles:
		// important for Hass: H264 codec, width, height
		b = onvif.GetProfilesResponse(profilesOf(describe(sources)))

	case onvif.MediaGetProfile:
		profile := findProfile(sources, findToken(b, "ProfileToken"))
		if profile == nil {
			fault(w, "NoProfile", "no such profile")
			return
		}
		b = onvif.GetProfileResponse(profile)

	case onvif.MediaGetVideoSourceConfigurations:
		// important for Happytime Onvif Client
		b = onvif.GetVideoSourceConfigurationsResponse(describe(sources))

	case onvif.MediaGetVideoSourceConfiguration:
		source := findSource(sources, findToken(b, "ConfigurationToken"))
		if source == nil {
			fault(w, "NoConfig", "no such configuration")
			return
		}
		b = onvif.GetVideoSourceConfigurationResponse(source)

	case onvif.MediaGetVideoSourceConfigurationOptions:
		options, subcode := optionSources(sources, findToken(b, "ConfigurationToken"), findToken(b, "ProfileToken"))
		if options == nil {
			reason := "no such configuration"
			if subcode == "NoProfile" {
				reason = "no such profile"
			}
			fault(w, subcode, reason)
			return
		}
		b = onvif.GetVideoSourceConfigurationOptionsResponse(options)

	case onvif.MediaGetVideoEncoderConfigurations:
		b = onvif.GetVideoEncoderConfigurationsResponse(profilesOf(describe(sources)))

	case onvif.MediaGetVideoEncoderConfiguration:
		// the token of the encoder configuration is the one of its profile
		profile := findProfile(sources, findToken(b, "ConfigurationToken"))
		if profile == nil {
			fault(w, "NoConfig", "no such configuration")
			return
		}
		b = onvif.GetVideoEncoderConfigurationResponse(profile)

	case onvif.MediaGetVideoEncoderConfigurationOptions:
		token := findToken(b, "ProfileToken")
		if token == "" {
			token = findToken(b, "ConfigurationToken")
		}
		profile := findProfile(sources, token)
		if profile == nil {
			fault(w, "NoProfile", "no such profile")
			return
		}
		b = onvif.GetVideoEncoderConfigurationOptionsResponse(profile)

	case onvif.MediaGetStreamUri:
		if !isProfile(sources, findToken(b, "ProfileToken")) {
			fault(w, "NoProfile", "no such profile")
			return
		}

		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host // in case of Host without port
		}

		// the RTSP server finds the stream by the decoded path
		uri := "rtsp://" + host + ":" + rtsp.Port + "/" + url.PathEscape(findToken(b, "ProfileToken"))
		b = onvif.GetStreamUriResponse(uri)

	case onvif.MediaGetSnapshotUri:
		if !isProfile(sources, findToken(b, "ProfileToken")) {
			fault(w, "NoProfile", "no such profile")
			return
		}

		uri := protocol + "://" + r.Host + snapshotPath + "?src=" + url.QueryEscape(findToken(b, "ProfileToken"))
		b = onvif.GetSnapshotUriResponse(uri)

	default:
		notSupported(w, operation)
		log.Warn().Msgf("[onvif] unsupported operation: %s", operation)
		log.Debug().Msgf("[onvif] unsupported request:\n%s", b)
		return
	}

	log.Trace().Msgf("[onvif] server response:\n%s", b)

	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	if _, err = w.Write(b); err != nil {
		log.Error().Err(err).Caller().Send()
	}
}

// fault answers a request for something the server doesn't have
func fault(w http.ResponseWriter, subcode, reason string) {
	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(onvif.FaultResponse(subcode, reason))
}

// notSupported answers an action the server doesn't have with the fault the
// ONVIF core spec names for it. A client reads it as a SOAP fault: a plain
// text answer was no XML at all.
func notSupported(w http.ResponseWriter, operation string) {
	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError) // SOAP 1.2: a fault of the receiver
	_, _ = w.Write(onvif.NotSupportedResponse(operation + " is not supported"))
}

// findToken returns the stream name a token of the request stands for
func findToken(b []byte, tag string) string {
	return html.UnescapeString(onvif.FindTagValue(b, tag))
}

func apiOnvif(w http.ResponseWriter, r *http.Request) {
	src := r.URL.Query().Get("src")

	var items []*api.Source

	if src == "" {
		// optional ?timeout=SECONDS - WS-Discovery response window (default 5s,
		// max 60s), slow cameras may not answer within the default window
		var timeout time.Duration
		if s := r.URL.Query().Get("timeout"); s != "" {
			sec, err := strconv.Atoi(s)
			if err != nil || sec < 1 || sec > 60 {
				http.Error(w, "invalid timeout, expected seconds in range 1..60", http.StatusBadRequest)
				return
			}
			timeout = time.Duration(sec) * time.Second
		}

		devices, err := onvif.DiscoveryStreamingDevices(timeout)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		for _, device := range devices {
			u, err := url.Parse(device.URL)
			if err != nil {
				log.Warn().Str("url", device.URL).Msg("[onvif] broken")
				continue
			}

			if u.Scheme != "http" {
				log.Warn().Str("url", device.URL).Msg("[onvif] unsupported")
				continue
			}

			u.Scheme = "onvif"
			u.User = url.UserPassword("user", "pass")

			if u.Path == onvif.PathDevice {
				u.Path = ""
			}

			items = append(items, &api.Source{
				Name: u.Host,
				URL:  u.String(),
				Info: device.Name + " " + device.Hardware,
			})
		}
	} else {
		client, err := onvif.NewClient(src)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if l := log.Trace(); l.Enabled() {
			b, _ := client.MediaRequest(onvif.MediaGetProfiles)
			l.Msgf("[onvif] src=%s profiles:\n%s", src, b)
		}

		name, err := client.GetName()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		profiles, err := client.GetProfiles()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// src may already carry a query (or stale subtype/snapshot when probing a
		// stored source URL), rebuild it cleanly before appending our own params
		base, sep := src, "?"
		if u, err := url.Parse(onvif.SanitizeQuery(src)); err == nil {
			q := u.Query()
			q.Del("subtype")
			q.Del("snapshot")
			q.Del("timeout")
			u.RawQuery = q.Encode()
			base = u.String()
			if u.RawQuery != "" {
				sep = "&"
			}
		}

		for i, p := range profiles {
			items = append(items, &api.Source{
				Name:     name + " stream" + strconv.Itoa(i),
				URL:      base + sep + "subtype=" + p.Token,
				Encoding: p.Encoding,
				Width:    p.Width,
				Height:   p.Height,
			})
		}

		if len(profiles) > 0 && client.HasSnapshots() {
			items = append(items, &api.Source{
				Name: name + " snapshot",
				URL:  base + sep + "subtype=" + profiles[0].Token + "&snapshot",
			})
		}
	}

	api.ResponseSources(w, items)
}
