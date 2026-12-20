// Package sharedsession composes the Phase 3 Shared protocol primitives:
// sharedflow state machine validation, sharedproto strict deterministic-CBOR
// messages and relaywire encrypted relay-only framing. It is an integration
// primitive for the future executor; no daemon/executor wiring is claimed.
package sharedsession

import (
	"errors"
	"sync"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

var (
	ErrInvalidConfig = errors.New("sharedsession: invalid config")
	ErrFrameKind     = errors.New("sharedsession: frame kind does not match message type")
)

type Config struct {
	Role      sharedflow.Role
	Mode      sharedflow.Mode
	Machine   *sharedflow.Machine
	Transport *relaywire.Session
	Now       func() time.Time
}

// Session sends/receives encrypted protocol messages while enforcing state
// machine transitions on both sides.
type Session struct {
	mu        sync.Mutex
	role      sharedflow.Role
	mode      sharedflow.Mode
	machine   *sharedflow.Machine
	transport *relaywire.Session
	now       func() time.Time
}

func New(cfg Config) (*Session, error) {
	if cfg.Machine == nil || cfg.Transport == nil ||
		(cfg.Role != sharedflow.RoleRequester && cfg.Role != sharedflow.RoleDonor) ||
		(cfg.Mode != sharedflow.ModeWhole && cfg.Mode != sharedflow.ModePipeline) {
		return nil, ErrInvalidConfig
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Session{role: cfg.Role, mode: cfg.Mode, machine: cfg.Machine, transport: cfg.Transport, now: now}, nil
}

func kindFor(t sharedproto.Type) relaywire.FrameKind {
	if sharedproto.IsDataMessage(t) {
		return relaywire.FrameData
	}
	return relaywire.FrameControl
}

// Send validates/applies msg to the local state machine, encodes it with
// strict deterministic CBOR and seals it into a padded encrypted frame.
func (s *Session) Send(msg *sharedproto.Message) ([]byte, error) {
	if s == nil || msg == nil {
		return nil, ErrInvalidConfig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.machine.Handle(msg); err != nil {
		return nil, err
	}
	raw, err := sharedproto.Encode(msg)
	if err != nil {
		return nil, err
	}
	return s.transport.SealPadded(kindFor(msg.Type), raw, msg.PadTo)
}

// Receive opens/authenticates a frame, strict-decodes the message, verifies
// frame kind and applies it to the local state machine.
func (s *Session) Receive(frame []byte) (*sharedproto.Message, error) {
	if s == nil {
		return nil, ErrInvalidConfig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kind, plain, err := s.transport.Open(frame)
	if err != nil {
		return nil, err
	}
	msg, err := sharedproto.Decode(plain)
	if err != nil {
		return nil, err
	}
	if kind != kindFor(msg.Type) {
		return nil, ErrFrameKind
	}
	if err := s.machine.Handle(msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// State returns the metadata-only state snapshot.
func (s *Session) State() sharedflow.Snapshot {
	if s == nil || s.machine == nil {
		return sharedflow.Snapshot{}
	}
	return s.machine.State()
}

// Close wipes transport keys and marks the session closed.
func (s *Session) Close() {
	if s != nil && s.transport != nil {
		s.transport.Close()
	}
}
