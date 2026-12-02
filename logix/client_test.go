package logix

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/yatesdr/plcio/cip"
	"github.com/yatesdr/plcio/eip"
)

// When the underlying transport is down, the batch read paths must surface
// ErrConnectionLost at the top level instead of silently returning a nil error
// (which previously hid link drops behind per-tag errors).
func TestConnErrorIfDownSurfacesLostConnection(t *testing.T) {
	// A PLC with no Connection reports IsConnected() == false.
	c := &Client{plc: &PLC{}}

	err := c.connErrorIfDown()
	if err == nil {
		t.Fatal("expected an error when the connection is down, got nil")
	}
	if !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("expected errors.Is(err, ErrConnectionLost), got %v", err)
	}
}

// connErrorIfDown must not panic and must return nil when there is no plc to
// query, so callers in degenerate states don't get a spurious connection error.
func TestConnErrorIfDownNilPLC(t *testing.T) {
	c := &Client{}
	if err := c.connErrorIfDown(); err != nil {
		t.Fatalf("expected nil error when plc is nil, got %v", err)
	}
}

// A Forward Open object can remain populated after the EIP client tears down
// its socket. The transport state is authoritative in that situation.
func TestIsConnectedRejectsStaleCIPConnection(t *testing.T) {
	plc := &PLC{
		Connection: eip.NewEipClient("127.0.0.1"),
		cipConn:    &cip.Connection{},
	}

	if plc.IsConnected() {
		t.Fatal("expected disconnected when CIP state exists but the EIP transport is down")
	}

	err := (&Client{plc: plc}).connErrorIfDown()
	if !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("expected ErrConnectionLost for stale CIP state, got %v", err)
	}
}

func TestConfigureRoutingDefaultsToBackplaneSlot0(t *testing.T) {
	tests := []struct {
		name      string
		opts      []Option
		wantRoute []byte
		wantSlot  byte
		wantNil   bool
	}{
		{
			name:      "default options route to backplane slot 0",
			opts:      nil,
			wantRoute: []byte{0x01, 0x00},
			wantSlot:  0,
		},
		{
			name:      "explicit WithSlot(0) routes to backplane slot 0",
			opts:      []Option{WithSlot(0)},
			wantRoute: []byte{0x01, 0x00},
			wantSlot:  0,
		},
		{
			name:      "WithSlot(0) overrides earlier WithRoutePath",
			opts:      []Option{WithRoutePath([]byte{0x01, 0x02, 0x02, 0x05}), WithSlot(0)},
			wantRoute: []byte{0x01, 0x00},
			wantSlot:  0,
		},
		{
			name:      "WithSlot(3) routes to backplane slot 3",
			opts:      []Option{WithSlot(3)},
			wantRoute: []byte{0x01, 0x03},
			wantSlot:  3,
		},
		{
			name:      "WithMicro800 keeps empty direct route",
			opts:      []Option{WithMicro800()},
			wantRoute: []byte{},
			wantSlot:  0,
		},
		{
			name:      "explicit empty WithRoutePath keeps direct route",
			opts:      []Option{WithRoutePath([]byte{})},
			wantRoute: []byte{},
			wantSlot:  0,
		},
		{
			name:      "explicit custom WithRoutePath is preserved",
			opts:      []Option{WithRoutePath([]byte{0x01, 0x02, 0x02, 0x00})},
			wantRoute: []byte{0x01, 0x02, 0x02, 0x00},
			wantSlot:  0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &options{}
			for _, opt := range tc.opts {
				opt(cfg)
			}
			plc := &PLC{micro800: cfg.micro800}
			configureRouting(plc, cfg)

			if !bytes.Equal(plc.RoutePath, tc.wantRoute) {
				t.Fatalf("RoutePath = %x, want %x", plc.RoutePath, tc.wantRoute)
			}
			if plc.Slot != tc.wantSlot {
				t.Fatalf("Slot = %d, want %d", plc.Slot, tc.wantSlot)
			}
		})
	}
}

func TestUnconnectedSlot0ReadsRouteThroughBackplane(t *testing.T) {
	peer := newFakePeer(t, func(req []byte) []byte {
		switch req[0] {
		case 0x0a: // Multiple Service Packet
			return fakeMSP(req, func(sub []byte) []byte {
				return []byte{0xcc, 0, 0, 0, 0xc4, 0, 42, 0, 0, 0}
			})
		case 0x4c: // Read Tag
			return []byte{0xcc, 0, 0, 0, 0xc4, 0, 7, 0, 0, 0}
		default:
			t.Errorf("unexpected CIP service 0x%02x", req[0])
			return nil
		}
	})

	c := peer.newClient(t, false)
	cfg := &options{}
	WithSlot(0)(cfg)
	configureRouting(c.plc, cfg)

	vals, err := c.Read("TagA", "TagB")
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if len(vals) != 2 || vals[0].Error != nil || vals[1].Error != nil {
		t.Fatalf("unexpected Read results: %+v", vals)
	}
	if _, err := c.ReadWithCount("SingleTag", 1); err != nil {
		t.Fatalf("ReadWithCount failed: %v", err)
	}

	routes := peer.routeLog()
	if len(routes) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(routes))
	}
	for i, route := range routes {
		if !bytes.Equal(route, []byte{0x01, 0x00}) {
			t.Fatalf("request %d route = %x, want 0100", i, route)
		}
	}
}

func TestConvertToTypeUint64HighBitNoNegativeOverflow(t *testing.T) {
	c := &Client{}
	high := uint64(math.MaxInt64) + 100

	lrealBytes, err := c.convertToType(high, TypeLREAL)
	if err != nil {
		t.Fatal(err)
	}
	gotFloat := math.Float64frombits(binary.LittleEndian.Uint64(lrealBytes))
	if gotFloat <= 0 {
		t.Fatalf("LREAL conversion of high uint64 overflowed negative: %v", gotFloat)
	}

	strBytes, err := c.convertToType(high, TypeSTRING)
	if err != nil {
		t.Fatal(err)
	}
	gotStr := string(strBytes[4:])
	if gotStr != "9223372036854775907" {
		t.Fatalf("STRING conversion of high uint64 = %q, want 9223372036854775907", gotStr)
	}
}

func TestDecodeUDTCyclicTemplateDepthLimit(t *testing.T) {
	selfType := uint16(0x8001)
	tmpl := &Template{
		ID:   1,
		Name: "Cycle",
		Size: 4,
		Members: []TemplateMember{
			{Name: "Next", Type: selfType, Offset: 0},
		},
	}
	c := &Client{templates: map[uint16]*Template{1: tmpl}}
	// Must terminate cleanly instead of overflowing the stack.
	_, err := c.decodeUDTWithTemplateInternal(tmpl, make([]byte, 8), false)
	if err != nil {
		t.Fatalf("unexpected top-level error: %v", err)
	}
}
