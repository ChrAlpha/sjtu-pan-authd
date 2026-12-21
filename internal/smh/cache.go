package smh

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"os"
	"path/filepath"
)

// md5Cache maps file content, keyed by its size and CRC-64, to its MD5 in one
// small file per key under a directory. SMH reports size and CRC-64 but no
// MD5, so entries are recorded only from bytes this client transferred in
// full, and are looked up only by the metadata SMH reports for a file. Names,
// times and ETags never take part. The cache is best effort: an empty
// directory disables it, and any error is a miss.
type md5Cache string

func (c md5Cache) file(size int64, crc uint64) string {
	return filepath.Join(string(c), fmt.Sprintf("%016x-%d", crc, size))
}

// get returns the lowercase hex MD5 of the content, or "" on a miss.
func (c md5Cache) get(size int64, crc uint64) string {
	if c == "" {
		return ""
	}
	b, err := os.ReadFile(c.file(size, crc))
	if err != nil || len(b) != md5.Size*2 {
		return ""
	}
	for _, x := range b {
		if !('0' <= x && x <= '9' || 'a' <= x && x <= 'f') {
			return ""
		}
	}
	return string(b)
}

// put atomically replaces the entry so concurrent readers see a whole value.
func (c md5Cache) put(size int64, crc uint64, sum string) {
	if c == "" || c.get(size, crc) == sum || os.MkdirAll(string(c), 0o700) != nil {
		return
	}
	f, err := os.CreateTemp(string(c), ".tmp-*")
	if err != nil {
		return
	}
	_, werr := io.WriteString(f, sum)
	if cerr := f.Close(); werr != nil || cerr != nil || os.Rename(f.Name(), c.file(size, crc)) != nil {
		os.Remove(f.Name())
	}
}

// digest hashes content as it streams through.
type digest struct {
	n   int64
	crc hash.Hash64
	md5 hash.Hash
}

func newDigest() *digest {
	return &digest{crc: crc64.New(crcTable), md5: md5.New()}
}

func (d *digest) Write(p []byte) (int, error) {
	d.n += int64(len(p))
	d.crc.Write(p)
	d.md5.Write(p)
	return len(p), nil
}

func (d *digest) record(c md5Cache) {
	c.put(d.n, d.crc.Sum64(), hex.EncodeToString(d.md5.Sum(nil)))
}

// recorder records the digest of a download body once it ends cleanly with
// the announced length (want < 0 if unknown). Bodies closed early or ending
// in an error are never recorded.
type recorder struct {
	io.ReadCloser
	d     *digest
	want  int64
	cache md5Cache
}

func (r *recorder) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if r.d == nil {
		return n, err
	}
	r.d.Write(p[:n])
	if err != nil {
		if err == io.EOF && (r.want < 0 || r.d.n == r.want) {
			r.d.record(r.cache)
		}
		r.d = nil
	}
	return n, err
}
