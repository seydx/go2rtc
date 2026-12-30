package rtsp

import (
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/rtsp"
	"github.com/AlexxIT/go2rtc/pkg/tcp"
	"github.com/AlexxIT/go2rtc/pkg/yaml"
	"github.com/rs/zerolog"
)

func Init() {
	var conf struct {
		Mod config `yaml:"rtsp"`
	}

	conf.Mod = defaultConfig()

	app.LoadConfig(&conf)
	app.Info["rtsp"] = conf.Mod

	log = app.GetLogger("rtsp")

	// RTSP client support
	streams.HandleFunc("rtsp", rtspHandler)
	streams.HandleFunc("rtsps", rtspHandler)
	streams.HandleFunc("rtspx", rtspHandler)

	// RTSP server support
	address := conf.Mod.Listen
	if address == "" {
		return
	}

	ln, err := net.Listen("tcp", address)
	if err != nil {
		log.Error().Err(err).Msg("[rtsp] listen")
		return
	}

	_, Port, _ = net.SplitHostPort(address)

	log.Info().Str("addr", address).Msg("[rtsp] listen")

	setServerConfig(conf.Mod)
	api.OnConfigSave(reloadServerConfig)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			conf := serverConfig.Load()
			c := rtsp.NewServer(conn)
			c.PacketSize = conf.packetSize
			// skip check auth for localhost
			if conf.username != "" && !conn.RemoteAddr().(*net.TCPAddr).IP.IsLoopback() {
				c.Auth(conf.username, conf.password)
				c.Authorize = authorizeFunc(c)
			}
			go tcpHandler(c)
		}
	}()
}

type config struct {
	Listen       string `yaml:"listen" json:"listen"`
	Username     string `yaml:"username" json:"-"`
	Password     string `yaml:"password" json:"-"`
	DefaultQuery string `yaml:"default_query" json:"default_query"`
	PacketSize   uint16 `yaml:"pkt_size" json:"pkt_size,omitempty"`
}

func defaultConfig() config {
	return config{Listen: ":8554", DefaultQuery: "video&audio"}
}

// what a new connection to the server gets, a saved config changes it without a restart
type server struct {
	username, password string
	packetSize         uint16
	medias             []*core.Media
}

var serverConfig atomic.Pointer[server]

func setServerConfig(conf config) {
	s := &server{username: conf.Username, password: conf.Password, packetSize: conf.PacketSize}
	if query, err := url.ParseQuery(conf.DefaultQuery); err == nil {
		s.medias = ParseQuery(query)
	}
	serverConfig.Store(s)
}

// reloadServerConfig takes the login, the packet size and the default query
// of the config the API saved. The listener changes with the next start.
func reloadServerConfig(data []byte) {
	var conf struct {
		Mod config `yaml:"rtsp"`
	}
	conf.Mod = defaultConfig()
	if err := yaml.Unmarshal(data, &conf); err != nil {
		log.Warn().Err(err).Msg("[rtsp] server settings of the saved config")
		return
	}
	setServerConfig(conf.Mod)
}

type Handler func(conn *rtsp.Conn) bool

func HandleFunc(handler Handler) {
	handlers = append(handlers, handler)
}

var Port string

// internal

var log zerolog.Logger
var handlers []Handler

func rtspHandler(rawURL string) (core.Producer, error) {
	rawURL, rawQuery, _ := strings.Cut(rawURL, "#")

	conn := rtsp.NewClient(rawURL)
	conn.UserAgent = app.UserAgent

	if rawQuery != "" {
		query := streams.ParseQuery(rawQuery)
		conn.Backchannel = query.Get("backchannel") != "0"
		conn.Keepalive = core.Atoi(query.Get("keepalive"))
		conn.Keyframe = query.Get("keyframe")
		conn.Media = query.Get("media")
		conn.Timeout = core.Atoi(query.Get("timeout"))
		conn.HandshakeTimeout = core.Atoi(query.Get("handshake_timeout"))
		conn.Transport = query.Get("transport")
	} else {
		conn.Backchannel = true
	}

	if log.Trace().Enabled() {
		conn.Listen(func(msg any) {
			switch msg := msg.(type) {
			case *tcp.Request:
				log.Trace().Msgf("[rtsp] client request:\n%s", msg)
			case *tcp.Response:
				log.Trace().Msgf("[rtsp] client response:\n%s", msg)
			case string:
				log.Trace().Msgf("[rtsp] client msg: %s", msg)
			}
		})
	}

	// a connection left open counts against the camera's sessions until the
	// process collects it
	describe := func() error {
		if err := conn.Dial(); err != nil {
			return err
		}
		if err := conn.Describe(); err != nil {
			_ = conn.Close()
			return err
		}
		return nil
	}

	if err := describe(); err != nil {
		if !conn.Backchannel {
			return nil, err
		}
		log.Trace().Msgf("[rtsp] describe (backchannel=%t) err: %v", conn.Backchannel, err)

		// second try without backchannel, we need to reconnect
		conn.Backchannel = false
		if err = describe(); err != nil {
			return nil, err
		}
	}

	// A camera without a talk track gains nothing from a backchannel session,
	// and some never send a packet on a session opened with that header.
	if conn.Backchannel && !hasBackchannel(conn.Medias) {
		log.Trace().Msgf("[rtsp] no backchannel track offered, describe again without it")

		_ = conn.Close()
		conn.Backchannel = false
		conn.Medias = nil
		if err := describe(); err != nil {
			return nil, err
		}
	}

	return conn, nil
}

func hasBackchannel(medias []*core.Media) bool {
	for _, media := range medias {
		if media.Direction == core.DirectionSendonly {
			return true
		}
	}
	return false
}

func tcpHandler(conn *rtsp.Conn) {
	var name string
	var closer func()

	trace := log.Trace().Enabled()
	level := zerolog.WarnLevel

	conn.Listen(func(msg any) {
		if trace {
			switch msg := msg.(type) {
			case *tcp.Request:
				log.Trace().Msgf("[rtsp] server request:\n%s", msg)
			case *tcp.Response:
				log.Trace().Msgf("[rtsp] server response:\n%s", msg)
			}
		}

		switch msg {
		case rtsp.MethodDescribe:
			// a client may describe again on its connection (ex. Hikvision
			// ISC): it is attached already, the answer is the same session
			if closer != nil {
				return
			}

			if len(conn.URL.Path) == 0 {
				log.Warn().Msg("[rtsp] server empty URL on DESCRIBE")
				return
			}

			name = conn.URL.Path[1:]

			stream := streams.Get(name)
			if stream == nil {
				return
			}

			log.Debug().Str("stream", name).Msg("[rtsp] new consumer")

			conn.SessionName = app.UserAgent

			query := conn.URL.Query()
			conn.Medias = ParseQuery(query)
			if conn.Medias == nil {
				for _, media := range serverConfig.Load().medias {
					conn.Medias = append(conn.Medias, media.Clone())
				}
			}

			if query.Has("backchannel") && !conn.ListenOnly {
				backchannel := query.Get("backchannel")
				var codecs []*core.Codec

				for codecStr := range strings.SplitSeq(backchannel, ",") {
					codecs = append(codecs, core.ParseQueryCodec(codecStr))
				}

				conn.Medias = append(conn.Medias, &core.Media{
					Kind:      core.KindAudio,
					Direction: core.DirectionRecvonly,
					Codecs:    codecs,
				})
			}

			// Parse query parameters for GOP control
			if s := query.Get("gop"); s != "" {
				conn.UseGOP = core.Atoi(s) != 0
			} else {
				conn.UseGOP = true // Default: GOP enabled
			}

			// a login of the authorizer brought its own tag
			if conn.Tag == "" {
				conn.Tag = query.Get("tag")
			}

			if s := query.Get("pkt_size"); s != "" {
				conn.PacketSize = uint16(core.Atoi(s))
			}

			// param name like ffmpeg style https://ffmpeg.org/ffmpeg-protocols.html
			if s := query.Get("log_level"); s != "" {
				if lvl, err := zerolog.ParseLevel(s); err == nil {
					level = lvl
				}
			}

			// will help to protect looping requests to same source
			conn.Connection.Source = query.Get("source")

			if err := stream.AddConsumer(conn); err != nil {
				log.WithLevel(level).Err(err).Str("stream", name).Msg("[rtsp]")
				return
			}

			closer = func() {
				stream.RemoveConsumer(conn)
			}

		case rtsp.MethodAnnounce:
			if len(conn.URL.Path) == 0 {
				log.Warn().Msg("[rtsp] server empty URL on ANNOUNCE")
				return
			}

			name = conn.URL.Path[1:]

			stream := streams.Get(name)
			if stream == nil {
				return
			}

			query := conn.URL.Query()
			if s := query.Get("timeout"); s != "" {
				conn.Timeout = core.Atoi(s)
			}

			log.Debug().Str("stream", name).Msg("[rtsp] new producer")

			stream.AddProducer(conn)

			closer = func() {
				stream.RemoveProducer(conn)
			}
		}
	})

	if err := conn.Accept(); err != nil {
		if errors.Is(err, rtsp.FailedAuth) {
			log.Warn().Str("remote_addr", conn.Connection.RemoteAddr).Msg("[rtsp] failed authentication")
		} else if err != io.EOF {
			log.WithLevel(level).Err(err).Caller().Send()
		}
		if closer != nil {
			closer()
		}
		_ = conn.Close()
		return
	}

	for _, handler := range handlers {
		if handler(conn) {
			return
		}
	}

	if closer != nil {
		if err := conn.Handle(); err != nil {
			log.Debug().Err(err).Msg("[rtsp] handle")
		}

		closer()

		log.Debug().Str("stream", name).Msg("[rtsp] disconnect")
	}

	_ = conn.Close()
}

func ParseQuery(query map[string][]string) []*core.Media {
	if v := query["mp4"]; v != nil {
		return []*core.Media{
			{
				Kind:      core.KindVideo,
				Direction: core.DirectionSendonly,
				Codecs: []*core.Codec{
					{Name: core.CodecH264},
					{Name: core.CodecH265},
				},
			},
			{
				Kind:      core.KindAudio,
				Direction: core.DirectionSendonly,
				Codecs: []*core.Codec{
					{Name: core.CodecAAC},
				},
			},
		}
	}

	return core.ParseQuery(query)
}
