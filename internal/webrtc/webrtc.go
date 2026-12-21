package webrtc

import (
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/api/ws"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/streams"
	"github.com/AlexxIT/go2rtc/pkg/core"
	"github.com/AlexxIT/go2rtc/pkg/webrtc"
	"github.com/AlexxIT/go2rtc/pkg/yaml"
	pion "github.com/pion/webrtc/v4"
	"github.com/rs/zerolog"
)

func Init() {
	cfg := defaultConfig()

	app.LoadConfig(&cfg)

	log = app.GetLogger("webrtc")

	filters = cfg.Mod.Filters

	if log.Debug().Enabled() {
		itfs, _ := net.Interfaces()
		for _, itf := range itfs {
			addrs, _ := itf.Addrs()
			log.Debug().Msgf("[webrtc] interface %+v addrs %v", itf, addrs)
		}
	}

	setPeerConfig(&cfg)

	webrtc.OnNewListener = func(ln any) {
		switch ln := ln.(type) {
		case *net.TCPListener:
			log.Info().Stringer("addr", ln.Addr()).Msg("[webrtc] listen tcp")
		case *net.UDPConn:
			log.Info().Stringer("addr", ln.LocalAddr()).Msg("[webrtc] listen udp")
		}
	}

	var err error

	// create pionAPI with custom codecs list and custom network settings
	address, network, _ := strings.Cut(cfg.Mod.Listen, "/")
	serverAPI, err = webrtc.NewServerAPI(network, address, &filters)
	if err != nil {
		log.Error().Err(err).Caller().Send()
		return
	}

	// use same API for WebRTC server and client if no address
	clientAPI = serverAPI

	if address != "" {
		clientAPI, _ = webrtc.NewAPI()
	}

	PeerConnection = func(active bool) (*pion.PeerConnection, error) {
		conf := *pionConf.Load()
		// active - client, passive - server
		if active {
			return clientAPI.NewPeerConnection(conf)
		} else {
			return serverAPI.NewPeerConnection(conf)
		}
	}

	// async WebRTC server (two API versions)
	ws.HandleFunc("webrtc", asyncHandler)
	ws.HandleFunc("webrtc/offer", asyncHandler)
	ws.HandleFunc("webrtc/candidate", candidateHandler)

	// sync WebRTC server (two API versions)
	api.HandleFunc("api/webrtc", syncHandler)

	// WebRTC client
	streams.HandleFunc("webrtc", streamsHandler)

	api.OnConfigSave(reloadPeerConfig)
}

type config struct {
	Mod struct {
		Listen     string           `yaml:"listen"`
		Candidates []string         `yaml:"candidates"`
		IceServers []pion.ICEServer `yaml:"ice_servers"`
		Filters    webrtc.Filters   `yaml:"filters"`
	} `yaml:"webrtc"`
}

func defaultConfig() config {
	var cfg config
	cfg.Mod.Listen = ":8555"
	cfg.Mod.IceServers = []pion.ICEServer{
		{URLs: []string{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"}},
	}
	return cfg
}

var pionConf atomic.Pointer[pion.Configuration]

// setPeerConfig sets what the next connections get: the ICE servers, the
// candidates and the filter of the host candidates
func setPeerConfig(cfg *config) {
	pionConf.Store(&pion.Configuration{
		ICEServers:   cfg.Mod.IceServers,
		SDPSemantics: pion.SDPSemanticsUnifiedPlanWithFallback,
	})

	_, network, _ := strings.Cut(cfg.Mod.Listen, "/")
	setCandidates(network, cfg.Mod.Candidates, cfg.Mod.IceServers, cfg.Mod.Filters.Candidates)
}

// reloadPeerConfig takes the ICE servers, the candidates and the filter of the
// host candidates of the config the API saved. The listener and the other
// filters take a restart.
func reloadPeerConfig(data []byte) {
	cfg := defaultConfig()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		log.Warn().Err(err).Msg("[webrtc] settings of the saved config")
		return
	}
	setPeerConfig(&cfg)
}

var serverAPI, clientAPI *pion.API

var log zerolog.Logger

var PeerConnection func(active bool) (*pion.PeerConnection, error)

// above the 10 s the camera.ui client waits for a connection
var connectDeadline = 15 * time.Second

type ctxKey string

const (
	lastConnKey ctxKey = "webrtc/conn" // the peer of the latest offer on a websocket
	lastSeqKey  ctxKey = "webrtc/seq"
)

func sessionPeerConnection(iceServers []pion.ICEServer) (*pion.PeerConnection, error) {
	if iceServers == nil {
		return PeerConnection(false)
	}
	conf := *pionConf.Load()
	conf.ICEServers = iceServers
	return serverAPI.NewPeerConnection(conf)
}

func asyncHandler(tr *ws.Transport, msg *ws.Message) (err error) {
	var stream *streams.Stream
	var mode core.Mode

	query := tr.Request.URL.Query()
	if name := query.Get("src"); name != "" {
		stream, _ = streams.GetOrPatch(query)
		mode = core.ModePassiveConsumer
		log.Debug().Str("src", name).Msg("[webrtc] new consumer")
	} else if name = query.Get("dst"); name != "" {
		stream = streams.Get(name)
		mode = core.ModePassiveProducer
		log.Debug().Str("src", name).Msg("[webrtc] new producer")
	}

	if stream == nil {
		return errors.New(api.StreamNotFound)
	}

	var offer struct {
		Type       string           `json:"type"`
		SDP        string           `json:"sdp"`
		ICEServers []pion.ICEServer `json:"ice_servers"`
	}

	// V2 - json/object exchange, V1 - raw SDP exchange
	apiV2 := msg.Type == "webrtc"

	if apiV2 {
		if err = msg.Unmarshal(&offer); err != nil {
			return err
		}
	} else {
		offer.SDP = msg.String()
		offer.ICEServers = msg.ICEServers
	}

	// new offer from the same remote peer - renegotiation of existing PeerConnection
	if mode == core.ModePassiveConsumer {
		if conn := getConn(tr); conn != nil && conn.IsReOffer(offer.SDP) {
			return renegotiate(tr, stream, conn, offer.SDP, apiV2)
		}
	}

	pc, err := sessionPeerConnection(offer.ICEServers)
	if err != nil {
		log.Error().Err(err).Caller().Send()
		return err
	}

	var sendAnswer core.Waiter

	// protect from blocking on errors
	defer sendAnswer.Done(nil)

	conn := webrtc.NewConn(pc)
	conn.Mode = mode
	conn.Protocol = "ws"
	conn.UserAgent = tr.Request.UserAgent()
	conn.Tag = query.Get("tag")
	conn.Owner = query.Get("owner")
	// tagged viewers come from share links: one peer per websocket, so the relay's socket count is the viewer count
	tied := conn.Tag != ""

	tr.OnClose(func() {
		conn.CloseTransport()
		// a connected peer outlives its signaling, one still connecting can't
		if !conn.Connected() || tied {
			_ = conn.Close()
		}
	})

	// a client offering again on the same websocket gave up on its last peer
	var prev *webrtc.Conn
	superseded := false
	tr.WithContext(func(ctx map[any]any) {
		// handlers run concurrently, an older offer may get here last
		if last, _ := ctx[lastSeqKey].(uint64); last > msg.Seq {
			superseded = true
			return
		}
		ctx[lastSeqKey] = msg.Seq
		prev, _ = ctx[lastConnKey].(*webrtc.Conn)
		ctx[lastConnKey] = conn
	})
	if superseded {
		_ = conn.Close()
		return nil
	}
	if prev != nil && (!prev.Connected() || tied) {
		_ = prev.Close()
	}

	// Parse query parameters for GOP control
	if s := query.Get("gop"); s != "" {
		conn.UseGOP = core.Atoi(s) != 0
	} else {
		conn.UseGOP = true // Default: GOP enabled
	}

	conn.Listen(func(msg any) {
		switch msg := msg.(type) {
		case pion.PeerConnectionState:
			if msg != pion.PeerConnectionStateClosed {
				return
			}
			switch mode {
			case core.ModePassiveConsumer:
				stream.RemoveConsumer(conn)
			case core.ModePassiveProducer:
				stream.RemoveProducer(conn)
			}

		case *pion.ICECandidate:
			if !FilterCandidate(msg) {
				return
			}
			_ = sendAnswer.Wait()

			s := msg.ToJSON().Candidate
			log.Trace().Str("candidate", s).Msg("[webrtc] local ")
			tr.Write(&ws.Message{Type: "webrtc/candidate", Value: s})
		}
	})

	log.Trace().Msgf("[webrtc] offer:\n%s", offer.SDP)

	// 1. SetOffer, so we can get remote client codecs
	if err = conn.SetOffer(offer.SDP); err != nil {
		log.Warn().Err(err).Caller().Send()
		return err
	}

	switch mode {
	case core.ModePassiveConsumer:
		// Stop closes the PeerConnection, but a browser may only notice after
		// its ICE consent check times out. The websocket close is immediate.
		stream.OnEvict(conn, tr.Disconnect)

		// 2. AddConsumer, so we get new tracks
		if err = stream.AddConsumer(conn); err != nil {
			log.Debug().Err(err).Msg("[webrtc] add consumer")
			_ = conn.Close()
			return err
		}
	case core.ModePassiveProducer:
		stream.AddProducer(conn)
	}

	// 3. Exchange SDP without waiting all candidates
	answer, err := conn.GetAnswer()
	log.Trace().Msgf("[webrtc] answer\n%s", answer)
	conn.CloseUnlessConnected(connectDeadline)

	if err != nil {
		log.Error().Err(err).Caller().Send()
		return err
	}

	if apiV2 {
		desc := pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: answer}
		tr.Write(&ws.Message{Type: "webrtc", Value: desc})
	} else {
		tr.Write(&ws.Message{Type: "webrtc/answer", Value: answer})
	}

	sendAnswer.Done(nil)

	asyncCandidates(tr, conn)

	return nil
}

// getConn - get existing PeerConnection for this WebSocket transport
func getConn(tr *ws.Transport) (conn *webrtc.Conn) {
	tr.WithContext(func(ctx map[any]any) {
		conn, _ = ctx["webrtc"].(*webrtc.Conn)
	})
	return
}

// renegotiate - process new offer for existing PeerConnection.
// For example, browser changes audio direction from recvonly to sendrecv for two-way audio.
func renegotiate(tr *ws.Transport, stream *streams.Stream, conn *webrtc.Conn, offer string, apiV2 bool) error {
	log.Trace().Msgf("[webrtc] renegotiation offer:\n%s", offer)

	medias, err := conn.SetReOffer(offer)
	if err != nil {
		log.Warn().Err(err).Caller().Send()
		return err
	}

	// match only new medias, already matched medias continue to work
	if len(medias) > 0 {
		if err = stream.AddConsumerMedias(conn, webrtc.WithResampling(medias)); err != nil {
			// not fatal, answer anyway, so remote peer can continue with old medias
			log.Debug().Err(err).Msg("[webrtc] renegotiation add medias")
		}
	}

	answer, err := conn.GetAnswer()
	log.Trace().Msgf("[webrtc] renegotiation answer\n%s", answer)

	if err != nil {
		log.Error().Err(err).Caller().Send()
		return err
	}

	if apiV2 {
		desc := pion.SessionDescription{Type: pion.SDPTypeAnswer, SDP: answer}
		tr.Write(&ws.Message{Type: "webrtc", Value: desc})
	} else {
		tr.Write(&ws.Message{Type: "webrtc/answer", Value: answer})
	}

	// resend candidates from config in case of ICE restart
	for _, candidate := range GetCandidates() {
		tr.Write(&ws.Message{Type: "webrtc/candidate", Value: candidate})
	}

	return nil
}

func ExchangeSDP(stream *streams.Stream, offer, desc, userAgent, tag string, iceServers []pion.ICEServer) (answer string, err error) {
	pc, err := sessionPeerConnection(iceServers)
	if err != nil {
		log.Error().Err(err).Caller().Send()
		return
	}

	// create new webrtc instance
	conn := webrtc.NewConn(pc)
	conn.FormatName = desc
	conn.UserAgent = userAgent
	conn.Tag = tag
	conn.UseGOP = true
	conn.Protocol = "http"
	conn.Listen(func(msg any) {
		switch msg := msg.(type) {
		case pion.PeerConnectionState:
			if msg != pion.PeerConnectionStateClosed {
				return
			}
			if conn.Mode == core.ModePassiveConsumer {
				stream.RemoveConsumer(conn)
			} else {
				stream.RemoveProducer(conn)
			}
		}
	})

	// 1. SetOffer, so we can get remote client codecs
	log.Trace().Msgf("[webrtc] offer:\n%s", offer)

	if err = conn.SetOffer(offer); err != nil {
		log.Warn().Err(err).Caller().Send()
		return
	}

	if IsConsumer(conn) {
		conn.Mode = core.ModePassiveConsumer

		// 2. AddConsumer, so we get new tracks
		if err = stream.AddConsumer(conn); err != nil {
			log.Warn().Err(err).Caller().Send()
			_ = conn.Close()
			return
		}
	} else {
		conn.Mode = core.ModePassiveProducer

		stream.AddProducer(conn)
	}

	answer, err = conn.GetCompleteAnswer(GetCandidates(), FilterCandidate)
	log.Trace().Msgf("[webrtc] answer\n%s", answer)

	conn.CloseUnlessConnected(connectDeadline)

	if err != nil {
		log.Error().Err(err).Caller().Send()
	}

	return
}

func IsConsumer(conn *webrtc.Conn) bool {
	// if wants get video - consumer
	for _, media := range conn.GetMedias() {
		if media.Kind == core.KindVideo && media.Direction == core.DirectionSendonly {
			return true
		}
	}
	// if wants send video - producer
	for _, media := range conn.GetMedias() {
		if media.Kind == core.KindVideo && media.Direction == core.DirectionRecvonly {
			return false
		}
	}
	// if wants something - consumer
	for _, media := range conn.GetMedias() {
		if media.Direction == core.DirectionSendonly {
			return true
		}
	}
	return false
}
