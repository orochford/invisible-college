package localmodels

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
)

// Patch adds tensors from a Hugging Face safetensors file to a GGUF. It exists for BERT cross-encoders:
// llama.cpp's converter drops BERT's pooler ("we are only using BERT for embeddings"), but
// BertForSequenceClassification scores classifier(tanh(pooler(CLS))), and llama.cpp's rank pooling applies a
// "cls" dense layer with tanh before "cls.output" when the GGUF has one. Adding the pooler as cls.weight and
// cls.bias gives the model its real head back.
type Patch struct {
	Repo     string // e.g. cross-encoder/ms-marco-MiniLM-L12-v2
	Revision string // a commit, so the bytes cannot change under the pin
	File     string // model.safetensors
	Tensors  []PatchTensor
	// KV sets (or adds) metadata keys: string, uint32 or bool values.
	KV map[string]any
}

// PatchTensor copies one safetensors tensor (F32) into the GGUF under a new name, as F32.
type PatchTensor struct{ From, To string }

const (
	ggufMagic       = 0x46554747 // "GGUF" little-endian
	ggufTypeString  = 8
	ggufTypeArray   = 9
	ggufTypeUint32  = 4
	ggufTypeBool    = 7
	ggmlTypeF32     = 0
	defaultAlign    = 32
	maxHeaderString = 1 << 20
)

// ggufValueSize is the byte size of scalar GGUF value types.
var ggufValueSize = map[uint32]int{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

type ggufKV struct {
	key string
	raw []byte // the whole entry: key, type and value, as in the file
}

type ggufTensor struct {
	name   string
	dims   []uint64
	typ    uint32
	offset uint64
}

type ggufFile struct {
	version  uint32
	kvs      []ggufKV
	tensors  []ggufTensor
	align    uint64
	dataOff  int64 // where the tensor data starts in the file
	fileSize int64
}

// readGGUF parses the header of a GGUF v2/v3 file.
func readGGUF(path string) (*ggufFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	cr := &countingReader{r: bufio.NewReaderSize(f, 1<<20)}
	r := cr
	var hdr struct {
		Magic, Version uint32
		NTensors, NKV  uint64
	}
	if err := binary.Read(r, binary.LittleEndian, &hdr); err != nil {
		return nil, err
	}
	if hdr.Magic != ggufMagic || hdr.Version < 2 {
		return nil, errors.New("not a GGUF v2+ file")
	}
	g := &ggufFile{version: hdr.Version, align: defaultAlign, fileSize: st.Size()}
	for i := uint64(0); i < hdr.NKV; i++ {
		start := cr.n
		cr.rec = []byte{}
		key, err := readString(r)
		if err != nil {
			return nil, err
		}
		var typ uint32
		if err := binary.Read(r, binary.LittleEndian, &typ); err != nil {
			return nil, err
		}
		if err := skipValue(r, typ); err != nil {
			return nil, fmt.Errorf("gguf key %s: %w", key, err)
		}
		raw := cr.rec
		cr.rec = nil
		if int64(len(raw)) != cr.n-start {
			return nil, errors.New("gguf: internal read error")
		}
		g.kvs = append(g.kvs, ggufKV{key: key, raw: raw})
		if key == "general.alignment" && typ == ggufTypeUint32 {
			g.align = uint64(binary.LittleEndian.Uint32(raw[len(raw)-4:]))
		}
	}
	for i := uint64(0); i < hdr.NTensors; i++ {
		name, err := readString(r)
		if err != nil {
			return nil, err
		}
		var nd uint32
		if err := binary.Read(r, binary.LittleEndian, &nd); err != nil {
			return nil, err
		}
		if nd > 8 {
			return nil, fmt.Errorf("gguf tensor %s: %d dims", name, nd)
		}
		t := ggufTensor{name: name, dims: make([]uint64, nd)}
		if err := binary.Read(r, binary.LittleEndian, t.dims); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &t.typ); err != nil {
			return nil, err
		}
		if err := binary.Read(r, binary.LittleEndian, &t.offset); err != nil {
			return nil, err
		}
		g.tensors = append(g.tensors, t)
	}
	g.dataOff = alignUp(cr.n, int64(g.align))
	return g, nil
}

type countingReader struct {
	r   io.Reader
	n   int64
	rec []byte // when non-nil, bytes read are appended
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.rec != nil {
		c.rec = append(c.rec, p[:n]...)
	}
	return n, err
}

func readString(r io.Reader) (string, error) {
	var n uint64
	if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
		return "", err
	}
	if n > maxHeaderString {
		return "", fmt.Errorf("gguf string of %d bytes", n)
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return string(b), err
}

func skipValue(r io.Reader, typ uint32) error {
	if sz, ok := ggufValueSize[typ]; ok {
		_, err := io.CopyN(io.Discard, r, int64(sz))
		return err
	}
	switch typ {
	case ggufTypeString:
		_, err := readString(r)
		return err
	case ggufTypeArray:
		var et uint32
		var n uint64
		if err := binary.Read(r, binary.LittleEndian, &et); err != nil {
			return err
		}
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return err
		}
		if sz, ok := ggufValueSize[et]; ok {
			_, err := io.CopyN(io.Discard, r, int64(sz)*int64(n))
			return err
		}
		for i := uint64(0); i < n; i++ {
			if err := skipValue(r, et); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown gguf value type %d", typ)
}

func alignUp(n, a int64) int64 { return (n + a - 1) / a * a }

func putString(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint64(b, uint64(len(s)))
	return append(b, s...)
}

// patchedTensor is a tensor to append: GGUF dims (innermost first) and F32 data.
type patchedTensor struct {
	name string
	dims []uint64
	data []float32
}

// writePatched writes src's header with kv replaced/added and the extra tensors appended, then src's tensor
// data unchanged, then the new tensors' data.
func writePatched(srcPath, dstPath string, g *ggufFile, setKV map[string]any, extra []patchedTensor) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	for _, t := range extra {
		for _, old := range g.tensors {
			if old.name == t.name {
				return fmt.Errorf("gguf already has tensor %s", t.name)
			}
		}
	}
	var h []byte
	h = binary.LittleEndian.AppendUint32(h, ggufMagic)
	h = binary.LittleEndian.AppendUint32(h, g.version)
	h = binary.LittleEndian.AppendUint64(h, uint64(len(g.tensors)+len(extra)))
	keys := make([]string, 0, len(setKV))
	for k := range setKV {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var kvs [][]byte
	done := map[string]bool{}
	for _, kv := range g.kvs {
		if v, ok := setKV[kv.key]; ok {
			b, err := encodeKV(kv.key, v)
			if err != nil {
				return err
			}
			kvs = append(kvs, b)
			done[kv.key] = true
			continue
		}
		kvs = append(kvs, kv.raw)
	}
	for _, k := range keys {
		if !done[k] {
			b, err := encodeKV(k, setKV[k])
			if err != nil {
				return err
			}
			kvs = append(kvs, b)
		}
	}
	h = binary.LittleEndian.AppendUint64(h, uint64(len(kvs)))
	for _, kv := range kvs {
		h = append(h, kv...)
	}
	oldData := g.fileSize - g.dataOff
	for _, t := range g.tensors {
		h = putTensorInfo(h, t)
	}
	next := uint64(alignUp(oldData, int64(g.align)))
	offs := make([]uint64, len(extra))
	for i, t := range extra {
		offs[i] = next
		h = putTensorInfo(h, ggufTensor{name: t.name, dims: t.dims, typ: ggmlTypeF32, offset: next})
		next = uint64(alignUp(int64(next)+int64(4*len(t.data)), int64(g.align)))
	}
	if pad := alignUp(int64(len(h)), int64(g.align)) - int64(len(h)); pad > 0 {
		h = append(h, make([]byte, pad)...)
	}
	tmp := dstPath + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(out, 1<<20)
	fail := func(err error) error { out.Close(); os.Remove(tmp); return err }
	if _, err := w.Write(h); err != nil {
		return fail(err)
	}
	if _, err := src.Seek(g.dataOff, io.SeekStart); err != nil {
		return fail(err)
	}
	if _, err := io.CopyN(w, src, oldData); err != nil {
		return fail(err)
	}
	pos := uint64(oldData)
	for i, t := range extra {
		if _, err := w.Write(make([]byte, offs[i]-pos)); err != nil {
			return fail(err)
		}
		if err := binary.Write(w, binary.LittleEndian, t.data); err != nil {
			return fail(err)
		}
		pos = offs[i] + uint64(4*len(t.data))
	}
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dstPath)
}

func encodeKV(k string, v any) ([]byte, error) {
	b := putString(nil, k)
	switch v := v.(type) {
	case string:
		b = binary.LittleEndian.AppendUint32(b, ggufTypeString)
		return putString(b, v), nil
	case uint32:
		b = binary.LittleEndian.AppendUint32(b, ggufTypeUint32)
		return binary.LittleEndian.AppendUint32(b, v), nil
	case bool:
		b = binary.LittleEndian.AppendUint32(b, ggufTypeBool)
		if v {
			return append(b, 1), nil
		}
		return append(b, 0), nil
	}
	return nil, fmt.Errorf("gguf key %s: unsupported value %T", k, v)
}

func putTensorInfo(b []byte, t ggufTensor) []byte {
	b = putString(b, t.name)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(t.dims)))
	for _, d := range t.dims {
		b = binary.LittleEndian.AppendUint64(b, d)
	}
	b = binary.LittleEndian.AppendUint32(b, t.typ)
	return binary.LittleEndian.AppendUint64(b, t.offset)
}

// safetensorsTensors reads the named F32 tensors of a remote safetensors file with HTTP range requests (the
// header, then each tensor's bytes), returning them with GGUF dims (the shape reversed).
func safetensorsTensors(ctx context.Context, c *http.Client, url string, want []PatchTensor) ([]patchedTensor, error) {
	get := func(from, to int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", "bytes="+strconv.FormatInt(from, 10)+"-"+strconv.FormatInt(to-1, 10))
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent {
			return nil, fmt.Errorf("%s: HTTP %d for a range request", url, resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, to-from+1))
		if err == nil && int64(len(b)) != to-from {
			err = fmt.Errorf("%s: short range read (%d of %d bytes)", url, len(b), to-from)
		}
		return b, err
	}
	lenb, err := get(0, 8)
	if err != nil {
		return nil, err
	}
	n := int64(binary.LittleEndian.Uint64(lenb))
	if n <= 0 || n > 100<<20 {
		return nil, fmt.Errorf("%s: bad safetensors header length %d", url, n)
	}
	hb, err := get(8, 8+n)
	if err != nil {
		return nil, err
	}
	var hdr map[string]json.RawMessage
	if err := json.Unmarshal(hb, &hdr); err != nil {
		return nil, fmt.Errorf("%s: safetensors header: %w", url, err)
	}
	var out []patchedTensor
	for _, w := range want {
		raw, ok := hdr[w.From]
		if !ok {
			return nil, fmt.Errorf("%s has no tensor %s", url, w.From)
		}
		var ti struct {
			Dtype   string  `json:"dtype"`
			Shape   []int64 `json:"shape"`
			Offsets []int64 `json:"data_offsets"`
		}
		if err := json.Unmarshal(raw, &ti); err != nil || len(ti.Offsets) != 2 {
			return nil, fmt.Errorf("%s: tensor %s: bad header entry", url, w.From)
		}
		if ti.Dtype != "F32" {
			return nil, fmt.Errorf("%s: tensor %s is %s, want F32", url, w.From, ti.Dtype)
		}
		count := int64(1)
		dims := make([]uint64, len(ti.Shape))
		for i, d := range ti.Shape {
			count *= d
			dims[len(ti.Shape)-1-i] = uint64(d)
		}
		if ti.Offsets[1]-ti.Offsets[0] != 4*count {
			return nil, fmt.Errorf("%s: tensor %s: size does not match its shape", url, w.From)
		}
		b, err := get(8+n+ti.Offsets[0], 8+n+ti.Offsets[1])
		if err != nil {
			return nil, err
		}
		data := make([]float32, count)
		for i := range data {
			data[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
		}
		out = append(out, patchedTensor{name: w.To, dims: dims, data: data})
	}
	return out, nil
}
