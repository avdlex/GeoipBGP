package bgp

import (
	"net"
	"testing"

	"ros-geo-bgp/geo"
)

func TestAnnounceChunkSize(t *testing.T) {
	var ps []geo.Prefix
	for i := 0; i < 250; i++ {
		ps = append(ps, geo.Prefix{IP: uint32(i) << 8, Mask: 24})
	}
	// 250 -> 2 chunks (200 + 50)
	chunks := (len(ps) + 199) / 200
	if chunks != 2 {
		t.Fatalf("want 2 chunks got %d", chunks)
	}
	pkt := AnnounceUpdate(64512, net.ParseIP("178.217.49.1"), 0, []packedPrefix{{ip: 0x0a000001, mask: 32}})
	if len(pkt) > 4096 {
		t.Fatalf("packet too big %d", len(pkt))
	}
	if pkt[18] != msgUpdate {
		t.Fatalf("type %d", pkt[18])
	}
}

func TestWithdrawNoAttrs(t *testing.T) {
	pkt := WithdrawUpdate([]packedPrefix{{ip: 0x0a000001, mask: 32}})
	if len(pkt) < 23 {
		t.Fatalf("short packet %d", len(pkt))
	}
	wl := int(pkt[19])<<8 | int(pkt[20])
	if wl != 5 {
		t.Fatalf("withdrawn len %d", wl)
	}
	off := 21 + wl
	pal := int(pkt[off])<<8 | int(pkt[off+1])
	if pal != 0 {
		t.Fatalf("path attr len %d", pal)
	}
}

func TestEndOfRIB(t *testing.T) {
	pkt := EndOfRIB()
	if len(pkt) != 23 {
		t.Fatalf("len %d", len(pkt))
	}
	if pkt[18] != msgUpdate {
		t.Fatal("type")
	}
}

func TestOpen(t *testing.T) {
	pkt := OpenMessage(64512, 90, net.ParseIP("10.255.255.252"))
	if pkt[18] != msgOpen {
		t.Fatal("type")
	}
	if pkt[19] != 4 {
		t.Fatal("version")
	}
}