package driver

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yatesdr/plcio/eip"
)

func TestLogixRoutedCanonicalArrayWrite(t *testing.T) {
	var writes atomic.Int32
	host := eipPeer(t, func(req []byte) []byte {
		switch req[0] {
		case 0x5b, 0x54:
			return []byte{req[0] | 0x80, 0, 1, 0}
		case 0x55:
			return []byte{0xd5, 0, 1, 0}
		case 0x4c:
			return []byte{0xcc, 0, 0, 0, 0xc7, 0, 0, 0, 255, 255}
		case 0x0a:
			return []byte{0x8a, 0, 0, 0, 1, 0, 4, 0, 0xcc, 0, 0, 0, 0xc7, 0, 0, 0, 255, 255}
		case 0x4d:
			start := 2 + int(req[1])*2
			if !bytes.Equal(req[start:], []byte{0xc7, 0, 2, 0, 0, 0, 255, 255}) {
				t.Errorf("routed write %x", req)
			}
			writes.Add(1)
			return []byte{0xcd, 0, 0, 0}
		default:
			t.Errorf("CIP %x", req)
			return nil
		}
	})
	a, _ := NewLogixAdapter(&PLCConfig{Address: host, Family: FamilyLogix, ConnectionPath: "1,0", Timeout: time.Second})
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	values, err := a.Read([]TagRequest{{Name: "numbers"}})
	if err != nil || len(values) != 1 || values[0].Error != nil {
		t.Fatalf("%v %v", values, err)
	}
	if err = a.Write("numbers", values[0].Value); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 1 {
		t.Fatal("missing routed array write")
	}
}

// Reproduces a ControlLogix in slot 0 (no ConnectionPath) whose Forward Open
// fails and falls back to unconnected messaging. The Ethernet module rejects
// direct MSP (0x08) and Read Tag (0x05) requests; only requests wrapped in
// Unconnected Send (0x52) with backplane route [0x01, 0x00] reach the CPU.
func TestLogixSlot0FallbackUsesBackplaneRoute(t *testing.T) {
	var routedReads atomic.Int32
	endpoint := adapterPeerAt(t, "127.0.0.1:44818", func(conn net.Conn) {
		for {
			frame, err := eip.ReadFrame(conn)
			if err != nil {
				return
			}
			var reply *eip.Frame
			switch frame.Command {
			case 0x65:
				reply = frame.Reply(0, []byte{1, 0, 0, 0})
				reply.SessionHandle = 1234
			case 0x66:
				return
			case 0x6f:
				cpf, err := eip.ParseRRData(frame.Data)
				if err != nil {
					t.Error(err)
					return
				}
				packet, err := eip.ParseEipCommonPacket(cpf)
				if err != nil || len(packet.Items) != 2 {
					t.Errorf("CPF %v", err)
					return
				}
				req := packet.Items[1].Data
				var response []byte
				if len(req) > 3 && req[0] == 0x52 && req[2] == 0x20 && req[3] == 0x06 {
					// Unconnected Send to Connection Manager: verify backplane slot 0 route.
					start := 2 + int(req[1])*2
					msgLen := int(binary.LittleEndian.Uint16(req[start+2:]))
					embedded := req[start+4 : start+4+msgLen]
					routeOff := start + 4 + msgLen + msgLen%2
					routeWords := int(req[routeOff])
					routePath := req[routeOff+2 : routeOff+2+routeWords*2]
					if !bytes.Equal(routePath, []byte{0x01, 0x00}) {
						t.Errorf("unexpected UCMM route path %x, want 0100", routePath)
						return
					}
					switch embedded[0] {
					case 0x0a: // MSP
						routedReads.Add(1)
						response = []byte{0xd2, 0, 0, 0, 0x8a, 0, 0, 0, 1, 0, 4, 0, 0xcc, 0, 0, 0, 0xc4, 0, 99, 0, 0, 0}
					case 0x4c: // Read Tag
						routedReads.Add(1)
						response = []byte{0xd2, 0, 0, 0, 0xcc, 0, 0, 0, 0xc4, 0, 99, 0, 0, 0}
					default:
						t.Errorf("unexpected embedded CIP service 0x%02x", embedded[0])
						return
					}
				} else {
					switch req[0] {
					case 0x5b, 0x54: // Reject Forward Open to trigger unconnected fallback
						response = []byte{req[0] | 0x80, 0, 0x01, 0x01, 0x00, 0x01}
					case 0x0a: // Ethernet module rejects unrouted MSP with 0x08
						response = []byte{0x8a, 0, 0x08, 0}
					case 0x4c: // Ethernet module rejects unrouted Read Tag with 0x05 (Path Unknown)
						response = []byte{0xcc, 0, 0x05, 0}
					default:
						t.Errorf("unexpected direct CIP service 0x%02x", req[0])
						return
					}
				}
				data := []byte{0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0xb2, 0, 0, 0}
				binary.LittleEndian.PutUint16(data[14:16], uint16(len(response)))
				data = append(data, response...)
				reply = frame.Reply(0, data)
			default:
				t.Errorf("encap 0x%x", frame.Command)
				return
			}
			if _, err = conn.Write(reply.Bytes()); err != nil {
				return
			}
		}
	})
	host, _, _ := net.SplitHostPort(endpoint)

	a, err := NewLogixAdapter(&PLCConfig{
		Address: host,
		Family:  FamilyLogix,
		Slot:    0,
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if mode := a.ConnectionMode(); mode != "Unconnected messaging" {
		t.Fatalf("expected unconnected fallback, got %q", mode)
	}

	values, err := a.Read([]TagRequest{{Name: "PressCount"}})
	if err != nil {
		t.Fatalf("Read returned error: %v", err)
	}
	if len(values) != 1 || values[0].Error != nil {
		t.Fatalf("Read failed on slot 0 unconnected fallback: %+v", values)
	}
	if got := values[0].Value; got != int64(99) {
		t.Fatalf("Read value = %v (%T), want int64(99)", got, got)
	}
	if routedReads.Load() != 1 {
		t.Fatalf("expected 1 routed read, got %d", routedReads.Load())
	}
}
