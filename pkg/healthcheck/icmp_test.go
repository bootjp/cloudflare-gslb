package healthcheck

import (
	"context"
	"io"
	"net"
	"testing"

	"golang.org/x/net/icmp"
)

type echoPacket struct {
	body []byte
	from net.Addr
}

type echoPackets struct {
	in []echoPacket
}

func (r *echoPackets) ReadFrom(buf []byte) (int, net.Addr, error) {
	if len(r.in) == 0 {
		return 0, nil, io.EOF
	}
	packet := r.in[0]
	r.in = r.in[1:]
	return copy(buf, packet.body), packet.from, nil
}

func TestICMPProbeIgnoresUnrelatedReplies(t *testing.T) {
	for _, tc := range []struct {
		name          string
		protocol      int
		target, other string
	}{
		{"IPv4", 1, "192.0.2.1", "192.0.2.2"},
		{"IPv6", 58, "2001:db8::1", "2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &icmp.Echo{ID: 37, Seq: 5, Data: []byte("probe token")}
			target := net.ParseIP(tc.target)
			packet := func(from string, echo *icmp.Echo) echoPacket {
				t.Helper()
				msg := icmp.Message{Type: getICMPEchoReplyType(tc.protocol), Body: echo}
				data, err := msg.Marshal(nil)
				if err != nil {
					t.Fatal(err)
				}
				return echoPacket{data, &net.IPAddr{IP: net.ParseIP(from)}}
			}
			reader := &echoPackets{[]echoPacket{
				packet(tc.other, probe),
				packet(tc.target, &icmp.Echo{ID: 38, Seq: 5, Data: probe.Data}),
				packet(tc.target, &icmp.Echo{ID: 37, Seq: 6, Data: probe.Data}),
				packet(tc.target, &icmp.Echo{ID: 37, Seq: 5, Data: []byte("other token")}),
				{[]byte{0x1}, &net.IPAddr{IP: target}},
				packet(tc.target, probe),
			}}
			if err := waitForICMPEcho(context.Background(), reader, tc.protocol, target, probe); err != nil {
				t.Fatal(err)
			}
			if len(reader.in) != 0 {
				t.Fatalf("accepted an unrelated response with %d packets remaining", len(reader.in))
			}
		})
	}
}
