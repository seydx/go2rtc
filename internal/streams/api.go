package streams

import (
	"net/http"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/creds"
	"github.com/AlexxIT/go2rtc/pkg/hap"
	"github.com/AlexxIT/go2rtc/pkg/probe"
)

func apiStreamsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	streamsMu.Lock()
	result := make(map[string]string, len(streams))
	for name, stream := range streams {
		if strings.HasPrefix(name, "cui_") {
			result[name] = stream.Status()
		}
	}
	streamsMu.Unlock()
	api.ResponseJSON(w, result)
}

func apiStreams(w http.ResponseWriter, r *http.Request) {
	w = creds.SecretResponse(w)

	query := r.URL.Query()
	src := query.Get("src")

	// without source - return all streams list
	if src == "" && r.Method != "POST" {
		api.ResponseJSON(w, GetAll())
		return
	}

	// Not sure about all this API. Should be rewrited...
	switch r.Method {
	case "GET":
		stream := Get(src)
		if stream == nil {
			http.Error(w, "", http.StatusNotFound)
			return
		}

		cons := probe.Create("probe", query)
		if len(cons.Medias) != 0 {
			cons.WithRequest(r)
			if err := stream.AddConsumer(cons); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			api.ResponsePrettyJSON(w, stream)

			stream.RemoveConsumer(cons)
		} else {
			api.ResponsePrettyJSON(w, Get(src))
		}

	case "PUT":
		name := query.Get("name")
		if name == "" {
			name = src
		}

		if _, err := New(name, query["src"]...); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		sources, err := DecodeSources(query["src"]...)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if err := app.PatchConfig([]string{"streams", name}, sources); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}

	case "PATCH":
		name := query.Get("name")
		if name == "" {
			http.Error(w, "", http.StatusBadRequest)
			return
		}

		// support {input} templates: https://github.com/AlexxIT/go2rtc#module-hass
		if _, err := Patch(name, src); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}

	case "POST":
		// with dst - redirect source to dst
		if dst := query.Get("dst"); dst != "" {
			if stream := Get(dst); stream != nil {
				if err := Validate(src); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
				} else if err = stream.Play(src); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
				} else {
					api.ResponseJSON(w, stream)
				}
			} else if stream = Get(src); stream != nil {
				if err := Validate(dst); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
				} else if err = stream.Publish(dst); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
				}
			} else {
				http.Error(w, "", http.StatusNotFound)
			}
		} else {
			http.Error(w, "", http.StatusBadRequest)
		}

	case "DELETE":
		stream := Get(src)
		if stream != nil {
			if rawURL := FindPrefixURL("homekit", stream.Sources()); rawURL != "" {
				_ = hap.Unpair(rawURL)
			}
		}

		Delete(src)

		if err := app.PatchConfig([]string{"streams", src}, nil); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}
}

// the tracks of a preload request the way they were sent, so a config that
// holds this preload already is not written again
func preloadQuery(rawQuery string) string {
	var tracks []string
	for _, part := range strings.Split(rawQuery, "&") {
		key, _, _ := strings.Cut(part, "=")
		switch key {
		case core.KindVideo, core.KindAudio, "microphone":
			tracks = append(tracks, part)
		}
	}
	return strings.Join(tracks, "&")
}

func apiConsumer(w http.ResponseWriter, r *http.Request) {
	if r.Method != "DELETE" && r.Method != "POST" {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}

	query := r.URL.Query()

	// kill by tag (may match multiple consumers)
	if tag := query.Get("tag"); tag != "" {
		n := KillConsumersByTag(tag)
		if n == 0 {
			http.Error(w, "no consumer with that tag", http.StatusNotFound)
			return
		}
		api.ResponseJSON(w, map[string]any{"killed": n, "tag": tag})
		return
	}

	if owner := query.Get("owner"); owner != "" {
		n := KillConsumersByOwner(owner)
		if n == 0 {
			http.Error(w, "no consumer with that owner", http.StatusNotFound)
			return
		}
		api.ResponseJSON(w, map[string]any{"killed": n, "owner": owner})
		return
	}

	// kill by unique connection ID
	id := uint32(core.Atoi(query.Get("id")))
	if id == 0 {
		http.Error(w, "missing or invalid id/tag/owner", http.StatusBadRequest)
		return
	}

	if !KillConsumer(id) {
		http.Error(w, "consumer not found", http.StatusNotFound)
		return
	}

	api.ResponseJSON(w, map[string]any{"killed": true, "id": id})
}

func apiStreamsDOT(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()

	// Get a safe copy of streams for iteration
	allStreams := GetAll()

	dot := make([]byte, 0, 1024)
	dot = append(dot, "digraph {\n"...)
	if query.Has("src") {
		for _, name := range query["src"] {
			if stream := allStreams[name]; stream != nil {
				dot = AppendDOT(dot, stream)
			}
		}
	} else {
		for _, stream := range allStreams {
			dot = AppendDOT(dot, stream)
		}
	}
	dot = append(dot, '}')

	dot = []byte(creds.SecretString(string(dot)))

	api.Response(w, dot, "text/vnd.graphviz")
}

func apiPreload(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	src := query.Get("src")

	if r.Method == "GET" && src == "" {
		api.ResponseJSON(w, GetPreloads())
		return
	}

	switch r.Method {
	case "GET":
		// status stays "started" while a registered preload is re-attaching
		// in background, so callers reconciling by status don't re-add it;
		// attached/error tell whether it currently holds live tracks.
		response := struct {
			Src      string `json:"src"`
			Status   string `json:"status"`
			Attached bool   `json:"attached"`
			Query    string `json:"query,omitempty"`
			Error    string `json:"error,omitempty"`
		}{
			Src:    src,
			Status: "stopped",
		}

		if p := GetPreload(src); p != nil {
			response.Status = "started"
			response.Attached = p.Attached()
			response.Query = p.Query
			if err := p.Err(); err != nil {
				response.Error = err.Error()
			}
		}

		api.ResponseJSON(w, response)
	case "PUT":
		rawQuery := preloadQuery(r.URL.RawQuery)

		if err := AddPreload(src, rawQuery); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := app.PatchConfig([]string{"preload", src}, rawQuery); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}

	case "DELETE":
		if err := DelPreload(src); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := app.PatchConfig([]string{"preload", src}, nil); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}

	default:
		http.Error(w, "", http.StatusMethodNotAllowed)
	}
}

func apiSchemes(w http.ResponseWriter, r *http.Request) {
	api.ResponseJSON(w, SupportedSchemes())
}
