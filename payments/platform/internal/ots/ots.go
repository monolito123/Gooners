// Package ots dates a digest in the Bitcoin blockchain with OpenTimestamps
// (opentimestamps.org), so the platform's daily roots have a date nobody has to be trusted for
// (docs/03 §6.6). A calendar server promises to put the digest in a Bitcoin transaction; hours
// later the promise becomes a path of hashes from the digest to a block's Merkle root. Proofs
// are .ots files, which the reference client also checks (ots verify -d <digest> root.ots).
package ots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/trace"
)

const (
	magic = "\x00OpenTimestamps\x00\x00Proof\x00\xbf\x89\xe2\xe8\x84\xe8\x92\x94"

	opSHA256  = 0x08
	opAppend  = 0xf0
	opPrepend = 0xf1

	maxAnswer = 10_000 // bytes, as in the reference client
	maxDepth  = 256    // operations from the digest to an attestation
	maxBytes  = 4096
	finalAt   = 6 // blocks, the attesting one included, after which Bitcoin does not take one back
)

var (
	tagPending = [8]byte{0x83, 0xdf, 0xe3, 0x0d, 0x2e, 0xf9, 0x0c, 0x8e}
	tagBitcoin = [8]byte{0x05, 0x88, 0x96, 0x0d, 0x73, 0xd7, 0x19, 0x01}

	// easiest is the weakest target a block may have: 32 times easier than Bitcoin's in 2026.
	easiest = new(big.Int).Lsh(big.NewInt(1), 182)
)

// ErrPending means Bitcoin has not confirmed the digest yet.
var ErrPending = errors.New("ots: not confirmed by Bitcoin yet")

// path is one line of a proof: the operations from the digest to msg, and what attests msg (a
// calendar's promise, or a Bitcoin block with that Merkle root).
type path struct {
	ops []op
	msg []byte
	tag [8]byte
	val []byte
}

type op struct {
	code byte
	arg  string // what append and prepend add
}

func (o op) apply(msg []byte) ([]byte, error) {
	switch {
	case len(msg)+len(o.arg) > maxBytes:
		return nil, errors.New("ots: a message in the proof is too long")
	case o.code == opSHA256:
		h := sha256.Sum256(msg)
		return h[:], nil
	case o.code == opAppend:
		return slices.Concat(msg, []byte(o.arg)), nil
	case o.code == opPrepend:
		return slices.Concat([]byte(o.arg), msg), nil
	}
	return nil, fmt.Errorf("ots: calendars do not use operation %#x", o.code)
}

// parse reads a .ots file that proves digest.
func parse(digest, proof []byte) ([]path, error) {
	body, ok := bytes.CutPrefix(proof, slices.Concat([]byte(magic), []byte{1, opSHA256}, digest))
	if !ok || len(digest) != sha256.Size {
		return nil, errors.New("ots: not a proof of this digest")
	}
	return read(digest, body)
}

// file writes paths from digest as a .ots file.
func file(digest []byte, paths []path) []byte {
	return slices.Concat([]byte(magic), []byte{1, opSHA256}, digest, encode(paths))
}

// read decodes a timestamp of msg.
func read(msg, b []byte) ([]path, error) {
	r := bytes.NewReader(b)
	paths, err := readPaths(r, nil, msg)
	if err == nil && r.Len() > 0 {
		err = errors.New("ots: more bytes after the proof")
	}
	return paths, err
}

// readPaths reads the attestations and operations of msg, each operation followed by those of
// its result; 0xff comes before every item but the last.
func readPaths(r *bytes.Reader, ops []op, msg []byte) ([]path, error) {
	if len(ops) > maxDepth {
		return nil, errors.New("ots: the proof is too deep")
	}
	var out []path
	for {
		code, err := r.ReadByte()
		more := code == 0xff
		if more {
			code, err = r.ReadByte()
		}
		if err != nil {
			return nil, fmt.Errorf("ots: %w", err)
		}
		if code == 0 {
			p := path{ops: ops, msg: msg}
			if _, err := io.ReadFull(r, p.tag[:]); err != nil {
				return nil, fmt.Errorf("ots: %w", err)
			}
			if p.val, err = readBytes(r); err != nil {
				return nil, err
			}
			out = append(out, p)
		} else {
			o := op{code: code}
			if code == opAppend || code == opPrepend {
				arg, err := readBytes(r)
				if err != nil {
					return nil, err
				}
				o.arg = string(arg)
			}
			next, err := o.apply(msg)
			if err != nil {
				return nil, err
			}
			sub, err := readPaths(r, slices.Concat(ops, []op{o}), next)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
		if !more {
			return out, nil
		}
	}
}

func readBytes(r *bytes.Reader) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("ots: %w", err)
	}
	if n > maxBytes || n > uint64(r.Len()) { // #nosec G115 -- Len is never negative
		return nil, errors.New("ots: a field runs past the proof")
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return b, err
}

func encodeBytes(b []byte) []byte {
	return append(binary.AppendUvarint(nil, uint64(len(b))), b...)
}

// encode writes paths from one message; those that start with the same operation share it.
func encode(paths []path) []byte {
	var items [][]byte
	var ops []op
	after := map[op][]path{}
	for _, p := range paths {
		if len(p.ops) == 0 {
			items = append(items, slices.Concat([]byte{0}, p.tag[:], encodeBytes(p.val)))
			continue
		}
		o := p.ops[0]
		if after[o] == nil {
			ops = append(ops, o)
		}
		p.ops = p.ops[1:]
		after[o] = append(after[o], p)
	}
	for _, o := range ops {
		item := []byte{o.code}
		if o.code != opSHA256 {
			item = append(item, encodeBytes([]byte(o.arg))...)
		}
		items = append(items, append(item, encode(after[o])...))
	}
	var out []byte
	for i, item := range items {
		if i < len(items)-1 {
			out = append(out, 0xff)
		}
		out = append(out, item...)
	}
	return out
}

// Client stamps digests with calendars and checks their proofs against Bitcoin's blocks.
type Client struct {
	Calendars []string // https://alice.btc.calendar.opentimestamps.org, …
	Explorer  string   // an Esplora API, your own node's or a public explorer's: block headers
	HTTP      *http.Client
	Easiest   *big.Int // the weakest target a block may have; nil: 32 times easier than Bitcoin's in 2026
}

// Block is the Bitcoin block that dates a digest: it existed before the block did.
type Block struct {
	Height int64     `json:"height"`
	Hash   string    `json:"hash"`
	Time   time.Time `json:"time"` // as the miner set it: good to about two hours
}

// Advance takes digest's proof (nil the first time) as far as it goes today. A calendar the
// proof does not name yet is asked to commit to the digest, the others whether Bitcoin confirmed
// their promise. Once it did, the proof is only the path to that block. The proof returned is
// good even when err reports calendars that failed.
func (c *Client) Advance(ctx context.Context, digest, proof []byte) ([]byte, *Block, error) {
	var paths []path
	if proof != nil {
		var err error
		if paths, err = parse(digest, proof); err != nil {
			return nil, nil, err
		}
	}
	type answer struct {
		promises []path
		proof    []byte
		block    *Block
		err      error
	}
	answers := make([]answer, len(c.Calendars))
	var wg sync.WaitGroup
	for i, calendar := range c.Calendars {
		wg.Go(func() {
			a := &answers[i]
			mine := func(p path) bool { return p.tag == tagPending && bytes.Equal(p.val, encodeBytes([]byte(calendar))) }
			if k := slices.IndexFunc(paths, mine); k >= 0 {
				a.proof, a.block, a.err = c.redeem(ctx, calendar, digest, paths[k])
				return
			}
			got, err := c.fetch(ctx, http.MethodPost, calendar+"/digest", digest)
			if err == nil {
				a.promises, err = read(digest, got)
			}
			a.promises = slices.DeleteFunc(a.promises, func(p path) bool { return !mine(p) })
			if err == nil && len(a.promises) == 0 {
				err = fmt.Errorf("ots: %s promised nothing in its own name (a pool, not a calendar?)", calendar)
			}
			a.err = err
		})
	}
	wg.Wait()
	var first *answer
	var errs []error
	for i := range answers {
		a := &answers[i]
		errs = append(errs, a.err)
		paths = append(paths, a.promises...)
		if a.block != nil && (first == nil || a.block.Height < first.block.Height) {
			first = a
		}
	}
	if first != nil {
		return first.proof, first.block, nil
	}
	if len(paths) == 0 {
		return nil, nil, errors.Join(errs...)
	}
	return file(digest, paths), nil, errors.Join(errs...)
}

// redeem asks calendar what became of its promise, and checks the block it names. Nothing, with
// no error, means Bitcoin has not confirmed it yet.
func (c *Client) redeem(ctx context.Context, calendar string, digest []byte, promise path) ([]byte, *Block, error) {
	got, err := c.fetch(ctx, http.MethodGet, calendar+"/timestamp/"+hex.EncodeToString(promise.msg), nil)
	if errors.Is(err, ErrPending) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	paths, err := read(promise.msg, got)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", calendar, err)
	}
	for _, p := range paths {
		if p.tag != tagBitcoin {
			continue
		}
		p.ops = slices.Concat(promise.ops, p.ops)
		proof := file(digest, []path{p})
		block, err := c.Verify(ctx, digest, proof)
		if errors.Is(err, ErrPending) {
			return nil, nil, nil
		} else if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", calendar, err)
		}
		return proof, block, nil
	}
	return nil, nil, nil
}

// Verify returns the Bitcoin block proof leads digest to, or ErrPending.
func (c *Client) Verify(ctx context.Context, digest, proof []byte) (*Block, error) {
	paths, err := parse(digest, proof)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(paths, func(p path) bool { return p.tag == tagBitcoin })
	if i < 0 {
		return nil, ErrPending
	}
	height, n := binary.Uvarint(paths[i].val)
	if n != len(paths[i].val) || height > 1<<31 {
		return nil, errors.New("ots: the proof names no block")
	}
	return c.block(ctx, int64(height), paths[i].msg) // #nosec G115 -- bounded above
}

// block reads the block at height and checks that its Merkle root is root. The header must
// carry Bitcoin's proof of work, so an explorer cannot make one up.
func (c *Client) block(ctx context.Context, height int64, root []byte) (*Block, error) {
	hash, err := c.text(ctx, "/block-height/"+strconv.FormatInt(height, 10))
	if err != nil {
		return nil, err
	}
	if h, err := hex.DecodeString(hash); err != nil || len(h) != sha256.Size {
		return nil, fmt.Errorf("ots: the explorer has no block %d", height)
	}
	text, err := c.text(ctx, "/block/"+hash+"/header")
	if err != nil {
		return nil, err
	}
	header, err := hex.DecodeString(text)
	if err != nil || len(header) != 80 {
		return nil, fmt.Errorf("ots: the explorer's block %d has no header", height)
	}
	once := sha256.Sum256(header)
	id := sha256.Sum256(once[:])
	slices.Reverse(id[:]) // Bitcoin writes hashes backwards
	bits := binary.LittleEndian.Uint32(header[72:])
	target := new(big.Int).Lsh(big.NewInt(int64(bits&0x7fffff)), 8*uint(max(bits>>24, 3)-3))
	weakest := easiest
	if c.Easiest != nil {
		weakest = c.Easiest
	}
	switch {
	case hex.EncodeToString(id[:]) != hash || new(big.Int).SetBytes(id[:]).Cmp(target) > 0 || target.Cmp(weakest) > 0:
		return nil, fmt.Errorf("ots: the explorer's block %d does not carry Bitcoin's proof of work", height)
	case !bytes.Equal(header[36:68], root):
		return nil, fmt.Errorf("ots: the proof does not lead to block %d", height)
	}
	tip, err := c.text(ctx, "/blocks/tip/height")
	if err != nil {
		return nil, err
	}
	if n, err := strconv.ParseInt(tip, 10, 64); err != nil || n-height+1 < finalAt {
		return nil, ErrPending
	}
	return &Block{Height: height, Hash: hash, Time: time.Unix(int64(binary.LittleEndian.Uint32(header[68:])), 0).UTC()}, nil
}

func (c *Client) text(ctx context.Context, path string) (string, error) {
	b, err := c.fetch(ctx, http.MethodGet, c.Explorer+path, nil)
	return strings.TrimSpace(string(b)), err
}

// fetch calls a calendar or the explorer. A 404 is ErrPending: what a calendar answers until
// Bitcoin confirms, and an explorer that has not seen the block yet.
func (c *Client) fetch(ctx context.Context, method, url string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.opentimestamps.v1, text/plain")
	hc := c.HTTP
	if hc == nil {
		hc = trace.HTTP(10 * time.Second)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ots: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	switch {
	case resp.StatusCode == http.StatusNotFound && method == http.MethodGet:
		return nil, ErrPending
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("ots: %s answered HTTP %d", url, resp.StatusCode)
	case err != nil:
		return nil, fmt.Errorf("ots: %s: %w", url, err)
	case len(b) > maxAnswer:
		return nil, fmt.Errorf("ots: %s answered more than %d bytes", url, maxAnswer)
	}
	return b, nil
}
