package bgp

import (
	"encoding/binary"
	"errors"
	"net"
)

// BGP message types
const (
	msgOpen         = 1
	msgUpdate       = 2
	msgKeepalive    = 4
	msgNotification = 3
)

// Attribute type codes
const (
	attrOrigin   = 1
	attrASPath   = 2
	attrNextHop  = 3
	attrCommunity = 8
)

// header is 16 bytes 0xFF + 2 byte length + 1 byte type + body.
func header(msgType byte, body []byte) []byte {
	b := make([]byte, 19+len(body))
	for i := 0; i < 16; i++ {
		b[i] = 0xFF
	}
	binary.BigEndian.PutUint16(b[16:], uint16(19+len(body)))
	b[18] = msgType
	copy(b[19:], body)
	return b
}

// OpenMessage builds a BGP OPEN. as is 2-byte. holdTime seconds.
func OpenMessage(as uint16, holdTime uint16, routerID net.IP) []byte {
	// body: version(1)=4, myAS(2), holdtime(2), bgpid(4), optlen(1)=0
	body := make([]byte, 10)
	body[0] = 4
	binary.BigEndian.PutUint16(body[1:], as)
	binary.BigEndian.PutUint16(body[3:], holdTime)
	ip := routerID.To4()
	if ip == nil {
		ip = net.IPv4zero.To4()
	}
	copy(body[5:], ip)
	body[9] = 0
	return header(msgOpen, body)
}

// KeepaliveMessage is a 19-byte header only.
func KeepaliveMessage() []byte {
	return header(msgKeepalive, nil)
}

// EndOfRIB is an empty UPDATE (withdrawn len 0, path attr len 0).
func EndOfRIB() []byte {
	body := make([]byte, 4) // withdrawn len(2)=0 + path attr len(2)=0
	return header(msgUpdate, body)
}

// buildAttrs builds path attributes: ORIGIN, AS_PATH(2-byte), NEXT_HOP, optional COMMUNITY.
func buildAttrs(as uint16, nextHop net.IP, community uint32, withCommunity bool) []byte {
	var attrs []byte
	// ORIGIN: flags 0x40, type 1, len 1, value 0x00
	attrs = append(attrs, 0x40, attrOrigin, 0x01, 0x00)
	// AS_PATH: flags 0x40, type 2, len 4, AS_SEQUENCE(0x02), count 0x01, AS(2 bytes)
	attrs = append(attrs, 0x40, attrASPath, 0x04, 0x02, 0x01)
	var asb [2]byte
	binary.BigEndian.PutUint16(asb[:], as)
	attrs = append(attrs, asb[:]...)
	// NEXT_HOP: flags 0x40, type 3, len 4, ip
	attrs = append(attrs, 0x40, attrNextHop, 0x04)
	nh := nextHop.To4()
	if nh == nil {
		nh = net.IPv4zero.To4()
	}
	attrs = append(attrs, nh...)
	if withCommunity {
		// COMMUNITY: flags 0xc0, type 8, len 4, value
		attrs = append(attrs, 0xc0, attrCommunity, 0x04)
		var cb [4]byte
		binary.BigEndian.PutUint32(cb[:], community)
		attrs = append(attrs, cb[:]...)
	}
	return attrs
}

// encodeNLRI encodes prefixes into NLRI bytes (prefix + mask byte).
func encodeNLRI(prefixes []packedPrefix) []byte {
	var b []byte
	for _, p := range prefixes {
		b = append(b, p.mask)
		// number of bytes needed
		nbytes := (int(p.mask) + 7) / 8
		ipb := make([]byte, 4)
		binary.BigEndian.PutUint32(ipb, p.ip)
		b = append(b, ipb[:nbytes]...)
	}
	return b
}

type packedPrefix struct {
	ip   uint32
	mask uint8
}

// AnnounceUpdate builds an UPDATE announcing prefixes (chunk). community 0 disables.
func AnnounceUpdate(as uint16, nextHop net.IP, community uint32, prefixes []packedPrefix) []byte {
	nlri := encodeNLRI(prefixes)
	attrs := buildAttrs(as, nextHop, community, community != 0)
	body := make([]byte, 0, 2+2+len(attrs)+len(nlri))
	// withdrawn routes length = 0
	body = append(body, 0x00, 0x00)
	// total path attribute length
	var pal [2]byte
	binary.BigEndian.PutUint16(pal[:], uint16(len(attrs)))
	body = append(body, pal[:]...)
	body = append(body, attrs...)
	body = append(body, nlri...)
	return header(msgUpdate, body)
}

// WithdrawUpdate builds an UPDATE withdrawing prefixes (no path attributes).
func WithdrawUpdate(prefixes []packedPrefix) []byte {
	nlri := encodeNLRI(prefixes)
	body := make([]byte, 0, 2+2+len(nlri))
	var wl [2]byte
	binary.BigEndian.PutUint16(wl[:], uint16(len(nlri)))
	body = append(body, wl[:]...)
	body = append(body, nlri...)
	// total path attribute length = 0
	body = append(body, 0x00, 0x00)
	return header(msgUpdate, body)
}

// NotificationMessage builds a NOTIFICATION (8 bytes body: error code, subcode, data).
func NotificationMessage(code, subcode byte, data []byte) []byte {
	body := []byte{code, subcode}
	body = append(body, data...)
	return header(msgNotification, body)
}

// ErrNil is returned for invalid input.
var ErrNil = errors.New("bgp: nil input")