// Package otstest is an OpenTimestamps calendar and a block explorer for tests, over a chain
// whose blocks take next to no work to mine.
package otstest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/ots"
)

const (
	firstHeight = 900_000
	easyBits    = 0x207fffff // regtest's: every other hash is a block
)

// Server is a calendar at URL and an explorer at URL + "/api".
type Server struct {
	URL      string
	Down     atomic.Bool // the calendar answers 503
	Requests atomic.Int32
	Forge    atomic.Bool // the calendar names blocks that do not hold what it promised

	srv      *httptest.Server
	mu       sync.Mutex
	promised [][]byte
	mined    map[string]int // commitment → block
	headers  [][]byte
}

// New starts a server; Close stops it.
func New() *Server {
	s := &Server{mined: map[string]int{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	return s
}

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// Client asks calendars, and this server's explorer for blocks.
func (s *Server) Client(calendars ...string) *ots.Client {
	return &ots.Client{Calendars: calendars, Explorer: s.URL + "/api", Easiest: new(big.Int).Lsh(big.NewInt(1), 255)}
}

// Mine adds n blocks to the chain; the first holds everything promised since the last one.
func (s *Server) Mine(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for range n {
		root := sha256.Sum256(fmt.Appendf(nil, "block %d", len(s.headers)))
		// One promise is the block's only transaction; the others wait for the next blocks.
		if len(s.promised) > 0 {
			once := sha256.Sum256(s.promised[0])
			root = sha256.Sum256(once[:])
			s.mined[hex.EncodeToString(s.promised[0])] = len(s.headers)
			s.promised = s.promised[1:]
		}
		h := make([]byte, 80)
		copy(h[36:], root[:])
		binary.LittleEndian.PutUint32(h[68:], uint32(time.Now().Unix())) // #nosec G115 -- a header's time has 32 bits
		binary.LittleEndian.PutUint32(h[72:], easyBits)
		for nonce := uint32(0); id(h)[0] > 0x7f; nonce++ {
			binary.LittleEndian.PutUint32(h[76:], nonce)
		}
		s.headers = append(s.headers, h)
	}
}

// id is a header's hash as Bitcoin writes it.
func id(header []byte) []byte {
	once := sha256.Sum256(header)
	h := sha256.Sum256(once[:])
	slices.Reverse(h[:])
	return h[:]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := strings.CutPrefix(r.URL.Path, "/api"); ok {
		s.explore(w, p)
		return
	}
	s.Requests.Add(1)
	if s.Down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/digest" {
		digest, _ := io.ReadAll(r.Body)
		salted := sha256.Sum256(append(digest, "salt"...))
		s.promised = append(s.promised, salted[:])
		_, _ = w.Write(append([]byte("\xf0\x04salt\x08\x00\x83\xdf\xe3\x0d\x2e\xf9\x0c\x8e"), field(field([]byte(s.URL)))...))
		return
	}
	n, ok := s.mined[strings.TrimPrefix(r.URL.Path, "/timestamp/")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.Forge.Load() {
		n++
	}
	height := binary.AppendUvarint(nil, uint64(firstHeight+n)) // #nosec G115 -- small and positive
	_, _ = w.Write(append([]byte("\x08\x08\x00\x05\x88\x96\x0d\x73\xd7\x19\x01"), field(height)...))
}

// field is b after its length, as .ots files write one.
func field(b []byte) []byte { return append(binary.AppendUvarint(nil, uint64(len(b))), b...) }

func (s *Server) explore(w http.ResponseWriter, path string) {
	if path == "/blocks/tip/height" {
		_, _ = fmt.Fprint(w, firstHeight+len(s.headers)-1)
		return
	}
	if h, ok := strings.CutPrefix(path, "/block-height/"); ok {
		if n, err := strconv.Atoi(h); err == nil && n >= firstHeight && n < firstHeight+len(s.headers) {
			_, _ = fmt.Fprint(w, hex.EncodeToString(id(s.headers[n-firstHeight])))
			return
		}
	}
	for _, h := range s.headers {
		if path == "/block/"+hex.EncodeToString(id(h))+"/header" {
			_, _ = fmt.Fprint(w, hex.EncodeToString(h))
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}
