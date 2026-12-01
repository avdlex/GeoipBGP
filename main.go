package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"ros-geo-bgp/bgp"
	"ros-geo-bgp/geo"
)

//go:embed web/index.html
var webFS embed.FS

// Config is the persisted configuration.
type Config struct {
	Sources   []Source        `json:"sources"`
	CIDRLists []string        `json:"cidr_lists"`
	NextHop   string          `json:"nexthop"`
	LocalAS   uint32          `json:"local_as"`
	BGPPort   int             `json:"bgp_port"`
	RouterID  string          `json:"router_id"`
	Peers     []bgp.PeerConfig `json:"peers"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// Source is one geo/dat source block.
type Source struct {
	URL     string   `json:"url"`
	Codes   []string `json:"codes"`
	Enabled bool     `json:"enabled"`
}

const dataDir = "/data"

var (
	mu       sync.Mutex
	cfg      Config
	prefixes []geo.Prefix
	sessions []*bgp.Session
	stopAll  = make(chan struct{})
	bgpLn    net.Listener
)

func defaultConfig() Config {
	return Config{
		Sources:  []Source{{}, {}, {}},
		LocalAS:  64512,
		BGPPort:  179,
		RouterID: "10.255.255.252",
		Peers:    []bgp.PeerConfig{{Name: "mt", RemoteAddr: "172.17.0.1", RemoteAS: 64512}},
	}
}

func loadConfig() {
	os.MkdirAll(dataDir, 0755)
	b, err := os.ReadFile(filepath.Join(dataDir, "config.json"))
	if err != nil {
		cfg = defaultConfig()
		return
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		cfg = defaultConfig()
	}
	if len(cfg.Sources) < 3 {
		for len(cfg.Sources) < 3 {
			cfg.Sources = append(cfg.Sources, Source{})
		}
	}
}

func saveConfig() {
	cfg.UpdatedAt = time.Now()
	b, _ := json.MarshalIndent(cfg, "", "  ")
	os.WriteFile(filepath.Join(dataDir, "config.json"), b, 0644)
}

func sourceKey(s Source) string {
	return "geo_" + strconv.Itoa(int(hashStr(s.URL)))
}

func hashStr(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// download fetches url to path.
func download(url, path string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errHTTP{resp.StatusCode}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadFrom(resp.Body)
	return err
}

type errHTTP struct{ c int }

func (e errHTTP) Error() string { return "http " + strconv.Itoa(e.c) }

// rebuild downloads (if stale), parses all sources, aggregates, and syncs BGP.
func rebuild(force bool) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	var all []geo.Prefix
	// geo/dat sources
	for _, s := range cfg.Sources {
		if !s.Enabled || s.URL == "" {
			continue
		}
		keep := make(map[string]bool, len(s.Codes))
		for _, c := range s.Codes {
			keep[strings.ToUpper(c)] = true
		}
		path := filepath.Join(dataDir, sourceKey(s)+".dat")
		if force {
			os.Remove(path)
		}
		if _, err := os.Stat(path); err != nil {
			if err := download(s.URL, path); err != nil {
				continue
			}
		}
		var raw []geo.Prefix
		_, err := geo.ParseGeoIPDat(path, keep, func(p geo.Prefix) { raw = append(raw, p) })
		if err != nil {
			continue
		}
		all = append(all, geo.MergeAndAggregate(raw)...)
	}
	// cidr lists: URLs and manual
	for _, line := range cfg.CIDRLists {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
			p := filepath.Join(dataDir, "list_"+strconv.Itoa(int(hashStr(line)))+".txt")
			if force {
				os.Remove(p)
			}
			if _, err := os.Stat(p); err != nil {
				if err := download(line, p); err != nil {
					continue
				}
			}
			if got, err := geo.ParseCIDRList(p); err == nil {
				all = append(all, got...)
			}
		} else {
			all = append(all, geo.ParseCIDRText(line)...)
		}
	}
	prefixes = geo.MergeAndAggregate(all)
	// sync sessions
	nh := net.ParseIP(cfg.NextHop)
	if nh == nil {
		nh = net.IPv4zero
	}
	community := uint32(cfg.LocalAS)
	for _, sess := range sessions {
		sess.Sync(prefixes, nh, community)
	}
	saveConfig()
	return len(prefixes), nil
}

func connectAll() {
	routerID := net.ParseIP(cfg.RouterID)
	if routerID == nil {
		routerID = net.IPv4zero
	}
	// close old sessions and listener
	for _, s := range sessions {
		s.Close()
	}
	sessions = nil
	close(stopAll)
	stopAll = make(chan struct{})
	if bgpLn != nil {
		bgpLn.Close()
		bgpLn = nil
	}
	// single shared BGP listener
	if cfg.BGPPort > 0 {
		if ln, err := net.Listen("tcp", ":"+strconv.Itoa(cfg.BGPPort)); err == nil {
			bgpLn = ln
			go bgpAcceptLoop(ln, routerID)
		}
	}
	for _, p := range cfg.Peers {
		sess := bgp.NewSession(p, uint16(cfg.LocalAS), 90, routerID)
		sessions = append(sessions, sess)
		go retryLoop(sess)
	}
}

// bgpAcceptLoop accepts inbound peers, matches session by RemoteAddr IP, handshakes and syncs.
func bgpAcceptLoop(ln net.Listener, routerID net.IP) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		host, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		mu.Lock()
		var sess *bgp.Session
		for _, s := range sessions {
			if s.RemoteHost() == host {
				sess = s
				break
			}
		}
		nh := net.ParseIP(cfg.NextHop)
		if nh == nil {
			nh = net.IPv4zero
		}
		var cur []geo.Prefix
		cur = append(cur, prefixes...)
		mu.Unlock()
		if sess == nil {
			conn.Close()
			continue
		}
		go func(c net.Conn, s *bgp.Session) {
			if err := s.Handshake(c); err != nil {
				c.Close()
				return
			}
			s.Sync(cur, nh, uint32(cfg.LocalAS))
		}(conn, sess)
	}
}

// retryLoop keeps the session connected with backoff (active dial).
func retryLoop(s *bgp.Session) {
	backoff := time.Second
	for {
		select {
		case <-stopAll:
			return
		default:
		}
		if s.IsConnected() {
			time.Sleep(time.Second)
			continue
		}
		if err := s.Connect(5 * time.Second); err == nil {
			nh := net.ParseIP(cfg.NextHop)
			if nh == nil {
				nh = net.IPv4zero
			}
			s.Sync(prefixes, nh, uint32(cfg.LocalAS))
			backoff = time.Second
			for s.IsConnected() {
				time.Sleep(time.Second)
			}
		}
		time.Sleep(backoff)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var nc Config
		if err := json.NewDecoder(r.Body).Decode(&nc); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		mu.Lock()
		cfg = nc
		if len(cfg.Sources) < 3 {
			for len(cfg.Sources) < 3 {
				cfg.Sources = append(cfg.Sources, Source{})
			}
		}
		mu.Unlock()
		connectAll()
		rebuild(false)
	}
	mu.Lock()
	b, _ := json.Marshal(cfg)
	mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func handleUpdate(w http.ResponseWriter, r *http.Request) {
	n, err := rebuild(true)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	json.NewEncoder(w).Encode(map[string]int{"prefixes": n})
}

func main() {
	loadConfig()
	// web
	sub, _ := fs.Sub(webFS, "web")
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			b, _ := fs.ReadFile(sub, "index.html")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	})
	http.HandleFunc("/api/config", handleConfig)
	http.HandleFunc("/api/update", handleUpdate)
	// initial load
	connectAll()
	go func() {
		rebuild(false)
		t := time.NewTicker(24 * time.Hour)
		for range t.C {
			rebuild(true)
		}
	}()
	port := envOr("PORT", "8080")
	http.ListenAndServe(":"+port, nil)
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}