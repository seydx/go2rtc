package streams

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/AlexxIT/go2rtc/pkg/core"
)

type Stream struct {
	producers []*Producer
	consumers []core.Consumer
	mu        sync.Mutex
	pending   atomic.Int32

	// sourcesGen counts source swaps, an attach that straddles one is refused
	sourcesGen uint64

	// bound: the producer receivers each consumer was attached to.
	// evictHooks: how to end a consumer's connection when it gets evicted.
	bound      map[core.Consumer][]*core.Receiver
	evictHooks map[core.Consumer]func()
}

func NewStream(source any) *Stream {
	s := newStream(source)
	for _, prod := range s.producers {
		prod.stream = s
	}
	return s
}

func newStream(source any) *Stream {
	switch source := source.(type) {
	case string:
		return &Stream{
			producers: []*Producer{NewProducer(source)},
		}
	case []string:
		s := new(Stream)
		for _, str := range source {
			s.producers = append(s.producers, NewProducer(str))
		}
		return s
	case []any:
		s := new(Stream)
		for _, src := range source {
			str, ok := src.(string)
			if !ok {
				log.Error().Msgf("[stream] NewStream: Expected string, got %v", src)
				continue
			}
			s.producers = append(s.producers, NewProducer(str))
		}
		return s
	case map[string]any:
		return newStream(source["url"])
	case nil:
		return new(Stream)
	default:
		panic(core.Caller())
	}
}

func (s *Stream) Sources() []string {
	s.mu.Lock()
	producers := s.producers
	s.mu.Unlock()

	sources := make([]string, 0, len(producers))
	for _, prod := range producers {
		prod.mu.RLock()
		sources = append(sources, prod.url)
		prod.mu.RUnlock()
	}
	return sources
}

// SetSource points the stream at a new input: PATCH /api/streams, a named
// GetOrPatch, Home Assistant's rtsp_to_webrtc. Template producers
// ("ffmpeg:{input}#video=copy") get the input filled in. A stream without
// templates swaps its primary source only — the others, ex. an exec companion
// reading the primary, keep theirs instead of collapsing into a second copy of
// the camera.
//
// A changed producer is replaced, never rewritten: its url and flags are read
// without locks across the package. Consumers reconnect against the new set,
// like on a config change. The same input again changes nothing, which
// matters because a named GetOrPatch repeats the patch on every client connect.
func (s *Stream) SetSource(input string) {
	s.mu.Lock()
	hasTemplate := false
	primary := -1
	for i, prod := range s.producers {
		if prod.template != "" {
			hasTemplate = true
		}
		if primary < 0 && !prod.attached() {
			primary = i
		}
	}

	producers := append([]*Producer(nil), s.producers...)
	var replaced []*Producer
	for i, prod := range producers {
		if hasTemplate && prod.template == "" || !hasTemplate && i != primary {
			continue
		}
		if next := prod.withSource(input); next != nil {
			producers[i] = next
			replaced = append(replaced, prod)
		}
	}

	if len(replaced) == 0 {
		s.mu.Unlock()
		return
	}
	s.producers = producers
	s.sourcesGen++
	consumers := append([]core.Consumer(nil), s.consumers...)
	s.mu.Unlock()

	notify(s)
	s.reconnectConsumers(consumers, replaced)
}

// in place, so name lookup and preload keep this stream: unchanged sources keep
// their producer, the rest is replaced, consumers reconnect against the new set
func (s *Stream) setSources(sources []string) bool {
	s.mu.Lock()
	reusable := make(map[string]*Producer, len(s.producers))
	var attached []*Producer
	for _, prod := range s.producers {
		if prod.attached() {
			attached = append(attached, prod)
		} else {
			reusable[prod.source] = prod
		}
	}

	changed := false
	producers := make([]*Producer, 0, len(sources)+len(attached))
	for _, source := range sources {
		if prod, ok := reusable[source]; ok {
			producers = append(producers, prod)
			delete(reusable, source)
			continue
		}
		prod := NewProducer(source)
		prod.stream = s
		producers = append(producers, prod)
		changed = true
	}
	if len(reusable) > 0 {
		changed = true
	}
	if !changed {
		s.mu.Unlock()
		return false
	}
	s.producers = append(producers, attached...)
	s.sourcesGen++
	consumers := append([]core.Consumer(nil), s.consumers...)
	s.mu.Unlock()

	notify(s)

	stale := make([]*Producer, 0, len(reusable))
	for _, prod := range reusable {
		stale = append(stale, prod)
	}
	s.reconnectConsumers(consumers, stale)
	return true
}

// reconnectConsumers finishes a producer swap: consumers reconnect against
// the new set, the replaced producers stop, the preload renegotiates.
func (s *Stream) reconnectConsumers(consumers []core.Consumer, replaced []*Producer) {
	for _, cons := range consumers {
		s.RemoveConsumer(cons)
	}
	for _, prod := range replaced {
		prod.stop()
	}
	if p := preloadOf(s); p != nil {
		go func() { _ = p.tryAttach() }()
	}
}

func (s *Stream) RemoveConsumer(cons core.Consumer) {
	_ = cons.Stop()

	s.mu.Lock()
	for i, consumer := range s.consumers {
		if consumer == cons {
			s.consumers = append(s.consumers[:i], s.consumers[i+1:]...)
			break
		}
	}
	s.forget(cons)
	s.mu.Unlock()

	notify(s)
	s.stopProducers()
}

// RemoveConsumerByID evicts the consumer, unlike RemoveConsumer its handler
// ends the client connection too.
func (s *Stream) RemoveConsumerByID(id uint32) bool {
	s.mu.Lock()
	var target core.Consumer
	for _, cons := range s.consumers {
		if c, ok := cons.(interface{ GetID() uint32 }); ok && c.GetID() == id {
			target = cons
			break
		}
	}
	s.mu.Unlock()

	if target == nil {
		return false
	}

	s.evict(target)
	return true
}

// RemoveConsumersByTag evicts the consumers, like RemoveConsumerByID.
func (s *Stream) RemoveConsumersByTag(tag string) int {
	if tag == "" {
		return 0
	}
	return s.removeConsumersWhere(func(cons core.Consumer) bool {
		c, ok := cons.(interface{ GetTag() string })
		return ok && c.GetTag() == tag
	})
}

// RemoveConsumersByOwner evicts the consumers, like RemoveConsumerByID.
func (s *Stream) RemoveConsumersByOwner(owner string) int {
	if owner == "" {
		return 0
	}
	return s.removeConsumersWhere(func(cons core.Consumer) bool {
		c, ok := cons.(interface{ GetOwner() string })
		return ok && c.GetOwner() == owner
	})
}

func (s *Stream) removeConsumersWhere(match func(core.Consumer) bool) int {
	s.mu.Lock()
	var targets []core.Consumer
	for _, cons := range s.consumers {
		if match(cons) {
			targets = append(targets, cons)
		}
	}
	s.mu.Unlock()

	for _, t := range targets {
		s.evict(t)
	}
	return len(targets)
}

func (s *Stream) AddProducer(prod core.Producer) {
	// a pushed producer has no source with #flags: it offers all its medias,
	// like a source without any
	producer := &Producer{
		conn: prod, state: stateExternal, url: "external", stream: s,
		backchannelEnabled: true, mixingEnabled: true, videoEnabled: true, audioEnabled: true,
	}
	s.mu.Lock()
	s.producers = append(s.producers, producer)
	s.mu.Unlock()
	notify(s)
}

func (s *Stream) RemoveProducer(prod core.Producer) {
	s.mu.Lock()
	for i, producer := range s.producers {
		if producer.conn == prod {
			s.producers = append(s.producers[:i], s.producers[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	notify(s)
}

// Status returns the aggregated stream status based on the first producer.
func (s *Stream) Status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.producers) == 0 {
		return "idle"
	}
	p := s.producers[0]
	if p.HasError() {
		return "error"
	}
	return p.State()
}

func (s *Stream) stopProducers() {
	if s.pending.Load() > 0 {
		log.Trace().Msg("[streams] skip stop pending producer")
		return
	}

	s.mu.Lock()
	for _, producer := range s.producers {
		if !producer.hasReaders() {
			producer.stop()
		}
	}
	s.mu.Unlock()
}

// offeredKinds lists the media kinds that connected, self-sufficient
// producers currently offer to consumers. Producers that only piggyback on
// others (#requirePrevAudio/#requirePrevVideo) don't count: a fresh attach
// could never obtain their media on its own, and chasing it would loop.
func (s *Stream) offeredKinds() map[string]bool {
	s.mu.Lock()
	producers := append([]*Producer(nil), s.producers...)
	s.mu.Unlock()

	kinds := map[string]bool{}
	for _, prod := range producers {
		if prod.requirePrevAudio || prod.requirePrevVideo {
			continue
		}
		prod.mu.RLock()
		conn := prod.conn
		prod.mu.RUnlock()
		if conn == nil {
			continue
		}
		for _, media := range prod.GetMedias() {
			if media.Direction == core.DirectionRecvonly {
				kinds[media.Kind] = true
			}
		}
	}
	return kinds
}

func (s *Stream) audioBefore(p *Producer) []*core.Codec {
	s.mu.Lock()
	producers := append([]*Producer(nil), s.producers...)
	s.mu.Unlock()

	var codecs []*core.Codec
	for _, prod := range producers {
		if prod == p {
			break
		}
		if prod.tiedToPrevious() {
			continue
		}
		for _, media := range prod.GetMedias() {
			if media.Kind == core.KindAudio && media.Direction == core.DirectionRecvonly {
				codecs = append(codecs, media.Codecs...)
			}
		}
	}
	return codecs
}

// isAudioStale returns true if all audio receivers across the started producers
// exist but have not received any packets recently. This detects cameras that
// advertise audio but stopped sending it (e.g. hardware issue).
func isAudioStale(producers []*Producer) bool {
	hasAudioReceiver := false
	for _, prod := range producers {
		prod.mu.RLock()
		started := prod.state >= stateStart
		receivers := prod.receivers
		prod.mu.RUnlock()
		if !started {
			continue
		}
		for _, recv := range receivers {
			if recv.Codec != nil && recv.Codec.IsAudio() {
				hasAudioReceiver = true
				if recv.IsActive(audioStaleThreshold) {
					return false // at least one audio receiver is active
				}
			}
		}
	}
	return hasAudioReceiver // all audio receivers are stale
}

func (s *Stream) MarshalJSON() ([]byte, error) {
	s.mu.Lock()
	// Copy references while holding lock, then release before marshaling
	// to avoid blocking during slow producer operations
	producers := s.producers
	consumers := s.consumers
	s.mu.Unlock()

	var info = struct {
		Producers []*Producer     `json:"producers"`
		Consumers []core.Consumer `json:"consumers"`
		Offers    *Offers         `json:"offers"`
	}{
		Producers: producers,
		Consumers: consumers,
		Offers:    OffersOf(s),
	}
	return json.Marshal(info)
}
