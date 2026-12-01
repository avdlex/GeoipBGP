package geo

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Prefix is a 5-byte IPv4 prefix: uint32 IP + uint8 mask length.
type Prefix struct {
	IP   uint32
	Mask uint8
}

// ipToUint32 converts a 4-byte IPv4 to host-order uint32.
func ipToUint32(ip net.IP) uint32 {
	ip = ip.To4()
	return binary.BigEndian.Uint32(ip)
}

// uint32ToIP converts host-order uint32 to 4-byte net.IP.
func uint32ToIP(v uint32) net.IP {
	b := make(net.IP, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

// rangeToPrefixes converts an inclusive [start,end] uint32 range to minimal CIDR set.
func rangeToPrefixes(start, end uint32) []Prefix {
	var out []Prefix
	for start <= end {
		// max size by alignment
		maxSize := uint32(1)
		if start == 0 {
			maxSize = 1 << 31
		} else {
			maxSize = start & (^start + 1)
		}
		// max size by remaining range
		size := end - start + 1
		if size < maxSize {
			maxSize = size
		}
		// mask length
		var mask uint8
		for m := maxSize; m > 1; m >>= 1 {
			mask++
		}
		mask = 32 - mask
		out = append(out, Prefix{IP: start, Mask: mask})
		start += maxSize
		if start == 0 { // overflow
			break
		}
	}
	return out
}

// MergeAndAggregate is the exported wrapper over mergeAndAggregate.
func MergeAndAggregate(raw []Prefix) []Prefix { return mergeAndAggregate(raw) }

// mergeAndAggregate takes raw prefixes, merges overlapping/adjacent ranges, returns minimal CIDR set sorted.
func mergeAndAggregate(raw []Prefix) []Prefix {
	if len(raw) == 0 {
		return nil
	}
	type rng struct{ s, e uint32 }
	ranges := make([]rng, 0, len(raw))
	for _, p := range raw {
		if p.Mask > 32 {
			continue
		}
		s := p.IP
		size := uint32(1) << (32 - p.Mask)
		e := s + size - 1
		if size == 0 { // mask 0
			s = 0
			e = 0xFFFFFFFF
		}
		ranges = append(ranges, rng{s, e})
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].s < ranges[j].s })
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.s <= last.e+1 { // adjacent or overlap (guard overflow)
			if r.e > last.e {
				last.e = r.e
			}
		} else {
			merged = append(merged, r)
		}
	}
	var out []Prefix
	for _, r := range merged {
		out = append(out, rangeToPrefixes(r.s, r.e)...)
	}
	return out
}

// readVarint reads a protobuf base-128 varint.
func readVarint(r *bufio.Reader) (uint64, error) {
	var x uint64
	var s uint
	for i := 0; ; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		if b < 0x80 {
			if i > 9 || i == 9 && b > 1 {
				return 0, io.ErrUnexpectedEOF
			}
			return x | uint64(b)<<s, nil
		}
		x |= uint64(b&0x7f) << s
		s += 7
	}
}

// ParseGeoIPDat streams a v2ray geoip.dat protobuf, calling fn for each CIDR whose country code is in keep.
// keep is a set of upper-case codes. Returns count of kept prefixes.
func ParseGeoIPDat(path string, keep map[string]bool, fn func(Prefix)) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	count := 0
	// top-level: repeated GeoIP field 1 (Wire Type 2)
	for {
		key, err := readVarint(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return count, err
		}
		field := key >> 3
		wt := key & 7
		if wt != 2 {
			return count, ErrBadWire
		}
		l, err := readVarint(r)
		if err != nil {
			return count, err
		}
		if field != 1 {
			if _, err := r.Discard(int(l)); err != nil {
				return count, err
			}
			continue
		}
		// read GeoIP submessage into memory (bounded by l)
		buf := make([]byte, l)
		if _, err := io.ReadFull(r, buf); err != nil {
			return count, err
		}
		c, err := parseGeoIPMsg(buf, keep, fn)
		count += c
		if err != nil {
			return count, err
		}
	}
	return count, nil
}

var ErrBadWire = &protoErr{"bad wire type"}

type protoErr struct{ s string }

func (e *protoErr) Error() string { return e.s }

// parseGeoIPMsg parses a single GeoIP message: field1=country_code(string), field2=repeated CIDR(msg).
func parseGeoIPMsg(buf []byte, keep map[string]bool, fn func(Prefix)) (int, error) {
	r := bufio.NewReaderSize(strings.NewReader(string(buf)), len(buf)+16)
	country := ""
	var cidrs [][]byte
	for {
		key, err := readVarint(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		field := key >> 3
		wt := key & 7
		switch wt {
		case 2:
			l, err := readVarint(r)
			if err != nil {
				return 0, err
			}
			b := make([]byte, l)
			if _, err := io.ReadFull(r, b); err != nil {
				return 0, err
			}
			if field == 1 {
				country = strings.ToUpper(string(b))
			} else if field == 2 {
				cidrs = append(cidrs, b)
			}
		case 0:
			if _, err := readVarint(r); err != nil {
				return 0, err
			}
		default:
			return 0, ErrBadWire
		}
	}
	if !keep[country] {
		return 0, nil
	}
	count := 0
	for _, cb := range cidrs {
		ip, mask, ok := parseCIDRMsg(cb)
		if !ok {
			continue
		}
		fn(Prefix{IP: ip, Mask: mask})
		count++
	}
	return count, nil
}

// parseCIDRMsg parses CIDR message: field1=ip(bytes), field2=prefix_length(uint32 varint).
func parseCIDRMsg(buf []byte) (uint32, uint8, bool) {
	r := bufio.NewReaderSize(strings.NewReader(string(buf)), len(buf)+16)
	var ip uint32
	var mask uint8
	haveIP, haveMask := false, false
	for {
		key, err := readVarint(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, false
		}
		field := key >> 3
		wt := key & 7
		switch wt {
		case 2:
			l, err := readVarint(r)
			if err != nil {
				return 0, 0, false
			}
			b := make([]byte, l)
			if _, err := io.ReadFull(r, b); err != nil {
				return 0, 0, false
			}
			if field == 1 && len(b) == 4 {
				ip = binary.BigEndian.Uint32(b)
				haveIP = true
			}
		case 0:
			v, err := readVarint(r)
			if err != nil {
				return 0, 0, false
			}
			if field == 2 {
				mask = uint8(v)
				haveMask = true
			}
		default:
			return 0, 0, false
		}
	}
	if !haveIP || !haveMask || mask > 32 {
		return 0, 0, false
	}
	return ip, mask, true
}

// ParseCIDRList reads a text file of CIDRs (one per line, # comments), returns aggregated prefixes.
func ParseCIDRList(path string) ([]Prefix, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var raw []Prefix
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if p, ok := parseCIDRStr(line); ok {
			raw = append(raw, p)
		}
	}
	return mergeAndAggregate(raw), sc.Err()
}

// ParseCIDRText parses inline CIDR text (newlines), returns aggregated prefixes.
func ParseCIDRText(text string) []Prefix {
	var raw []Prefix
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if p, ok := parseCIDRStr(line); ok {
			raw = append(raw, p)
		}
	}
	return mergeAndAggregate(raw)
}

func parseCIDRStr(s string) (Prefix, bool) {
	_, ipnet, err := net.ParseCIDR(s)
	if err != nil {
		return Prefix{}, false
	}
	ones, _ := ipnet.Mask.Size()
	ip := ipToUint32(ipnet.IP)
	return Prefix{IP: ip, Mask: uint8(ones)}, true
}

// EncodePrefixes serializes prefixes to 5-byte each (uint32 BE + uint8).
func EncodePrefixes(p []Prefix) []byte {
	b := make([]byte, 5*len(p))
	for i, x := range p {
		binary.BigEndian.PutUint32(b[i*5:], x.IP)
		b[i*5+4] = x.Mask
	}
	return b
}

// DecodePrefixes deserializes 5-byte records.
func DecodePrefixes(b []byte) []Prefix {
	n := len(b) / 5
	out := make([]Prefix, n)
	for i := 0; i < n; i++ {
		out[i] = Prefix{IP: binary.BigEndian.Uint32(b[i*5:]), Mask: b[i*5+4]}
	}
	return out
}

// PrefixesEqual compares two prefix sets.
func PrefixesEqual(a, b []Prefix) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DiffPrefixes returns added and removed (a - b = removed, b - a = added).
func DiffPrefixes(old, cur []Prefix) (added, removed []Prefix) {
	oldSet := make(map[Prefix]struct{}, len(old))
	for _, p := range old {
		oldSet[p] = struct{}{}
	}
	curSet := make(map[Prefix]struct{}, len(cur))
	for _, p := range cur {
		curSet[p] = struct{}{}
	}
	for p := range curSet {
		if _, ok := oldSet[p]; !ok {
			added = append(added, p)
		}
	}
	for p := range oldSet {
		if _, ok := curSet[p]; !ok {
			removed = append(removed, p)
		}
	}
	return added, removed
}

// FormatPrefixes renders prefixes as CIDR strings (for logging/debug).
func FormatPrefixes(p []Prefix) []string {
	out := make([]string, len(p))
	for i, x := range p {
		out[i] = uint32ToIP(x.IP).String() + "/" + strconv.Itoa(int(x.Mask))
	}
	return out
}