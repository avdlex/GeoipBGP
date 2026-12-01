package geo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRangeToPrefixes(t *testing.T) {
	// 10.0.0.0 - 10.0.0.255 -> /24
	s := ipToUint32([]byte{10, 0, 0, 0})
	p := rangeToPrefixes(s, s+255)
	if len(p) != 1 || p[0].Mask != 24 {
		t.Fatalf("%+v", p)
	}
	// 10.0.0.0 - 10.0.1.255 -> /23
	p = rangeToPrefixes(s, s+511)
	if len(p) != 1 || p[0].Mask != 23 {
		t.Fatalf("%+v", p)
	}
}

func TestMergeAdjacent(t *testing.T) {
	a := Prefix{IP: ipToUint32([]byte{10, 0, 0, 0}), Mask: 24}
	b := Prefix{IP: ipToUint32([]byte{10, 0, 1, 0}), Mask: 24}
	out := mergeAndAggregate([]Prefix{a, b})
	if len(out) != 1 || out[0].Mask != 23 {
		t.Fatalf("%+v", out)
	}
}

func TestParseCIDRText(t *testing.T) {
	out := ParseCIDRText("10.0.0.0/24\n# comment\n10.0.1.0/24\n")
	if len(out) != 1 || out[0].Mask != 23 {
		t.Fatalf("%+v", out)
	}
}

func TestEncodeDecode(t *testing.T) {
	in := []Prefix{{IP: 0x0a000000, Mask: 24}, {IP: 0xc0a80100, Mask: 32}}
	b := EncodePrefixes(in)
	if len(b) != 10 {
		t.Fatal(len(b))
	}
	out := DecodePrefixes(b)
	if !PrefixesEqual(in, out) {
		t.Fatalf("%+v %+v", in, out)
	}
}

func TestParseCIDRListFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "l.txt")
	os.WriteFile(p, []byte("1.2.3.0/24\n"), 0644)
	out, err := ParseCIDRList(p)
	if err != nil || len(out) != 1 {
		t.Fatalf("%v %+v", err, out)
	}
}