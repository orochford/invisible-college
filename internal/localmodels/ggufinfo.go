package localmodels

import (
	"encoding/binary"
	"math"
	"os"
	"strings"
)

// GGUFInfo is what a chat model's header says about running it: its architecture and size, the numbers the
// KV cache depends on, and whether its chat template knows about tools.
type GGUFInfo struct {
	Arch, Name   string
	Layers       int // <arch>.block_count
	CtxTrain     int // <arch>.context_length
	Embd         int // <arch>.embedding_length
	Heads        int // <arch>.attention.head_count
	HeadsKV      int // <arch>.attention.head_count_kv (= Heads when absent)
	KeyLen       int // <arch>.attention.key_length (= Embd/Heads when absent)
	ValLen       int
	FileType     int    // general.file_type (llama_ftype)
	Quant        string // from the file type: Q4_K_M, Q8_0, ...
	ChatTemplate string
	Size         int64
}

// Tools reports whether the chat template handles tool definitions (llama-server --jinja then parses tool
// calls: tool mode native); otherwise tools go through the constrained-JSON protocol.
func (g GGUFInfo) Tools() bool {
	t := g.ChatTemplate
	return strings.Contains(t, "tools") || strings.Contains(t, "tool_call")
}

// KVMB is the KV cache for ctx tokens at f16, in MB (an upper bound for hybrid models, whose recurrent layers
// keep no cache).
func (g GGUFInfo) KVMB(ctx int) int {
	kl, vl := g.KeyLen, g.ValLen
	if kl == 0 && g.Heads > 0 {
		kl = g.Embd / g.Heads
	}
	if vl == 0 {
		vl = kl
	}
	hk := g.HeadsKV
	if hk == 0 {
		hk = g.Heads
	}
	b := float64(g.Layers) * float64(hk) * float64(kl+vl) * float64(ctx) * 2
	return int(math.Ceil(b / (1 << 20)))
}

// ftypeNames: llama.cpp's llama_ftype values.
var ftypeNames = map[int]string{0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K",
	11: "Q3_K_S", 12: "Q3_K_M", 13: "Q3_K_L", 14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S", 17: "Q5_K_M", 18: "Q6_K",
	19: "IQ2_XXS", 20: "IQ2_XS", 21: "Q2_K_S", 22: "IQ3_XS", 23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S",
	27: "IQ3_M", 28: "IQ2_S", 29: "IQ2_M", 30: "IQ4_XS", 31: "IQ1_M", 32: "BF16", 36: "TQ1_0", 37: "TQ2_0", 38: "MXFP4"}

// ReadGGUFInfo reads a GGUF file's header.
func ReadGGUFInfo(path string) (GGUFInfo, error) {
	g, err := readGGUF(path)
	if err != nil {
		return GGUFInfo{}, err
	}
	kv := map[string]any{}
	for _, e := range g.kvs {
		if v, ok := decodeKV(e.raw); ok {
			kv[e.key] = v
		}
	}
	str := func(k string) string { s, _ := kv[k].(string); return s }
	num := func(k string) int {
		switch v := kv[k].(type) {
		case uint64:
			return int(v)
		case int64:
			return int(v)
		}
		return 0
	}
	in := GGUFInfo{Arch: str("general.architecture"), Name: str("general.name"), ChatTemplate: str("tokenizer.chat_template"),
		FileType: num("general.file_type"), Size: g.fileSize}
	a := in.Arch + "."
	in.Layers, in.CtxTrain, in.Embd = num(a+"block_count"), num(a+"context_length"), num(a+"embedding_length")
	in.Heads, in.HeadsKV = num(a+"attention.head_count"), num(a+"attention.head_count_kv")
	in.KeyLen, in.ValLen = num(a+"attention.key_length"), num(a+"attention.value_length")
	if _, ok := kv["general.file_type"]; ok {
		in.Quant = ftypeNames[in.FileType]
	}
	return in, nil
}

// decodeKV decodes a scalar or string value from a raw GGUF entry (arrays are left out: per-layer head counts
// come back as the first element).
func decodeKV(raw []byte) (any, bool) {
	if len(raw) < 12 {
		return nil, false
	}
	kl := binary.LittleEndian.Uint64(raw)
	if uint64(len(raw)) < 8+kl+4 {
		return nil, false
	}
	p := raw[8+kl:]
	typ := binary.LittleEndian.Uint32(p)
	return decodeValue(typ, p[4:])
}

func decodeValue(typ uint32, v []byte) (any, bool) {
	need := map[uint32]int{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}
	if n, ok := need[typ]; ok && len(v) < n {
		return nil, false
	}
	switch typ {
	case 0:
		return uint64(v[0]), true
	case 1:
		return int64(int8(v[0])), true
	case 2:
		return uint64(binary.LittleEndian.Uint16(v)), true
	case 3:
		return int64(int16(binary.LittleEndian.Uint16(v))), true
	case 4:
		return uint64(binary.LittleEndian.Uint32(v)), true
	case 5:
		return int64(int32(binary.LittleEndian.Uint32(v))), true
	case 6:
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(v))), true
	case 7:
		return v[0] != 0, true
	case 10:
		return binary.LittleEndian.Uint64(v), true
	case 11:
		return int64(binary.LittleEndian.Uint64(v)), true
	case 12:
		return math.Float64frombits(binary.LittleEndian.Uint64(v)), true
	case ggufTypeString:
		if len(v) < 8 {
			return nil, false
		}
		n := binary.LittleEndian.Uint64(v)
		if uint64(len(v)) < 8+n {
			return nil, false
		}
		return string(v[8 : 8+n]), true
	case ggufTypeArray:
		if len(v) < 12 {
			return nil, false
		}
		et, n := binary.LittleEndian.Uint32(v), binary.LittleEndian.Uint64(v[4:])
		if n == 0 || et == ggufTypeString || et == ggufTypeArray {
			return nil, false
		}
		return decodeValue(et, v[12:]) // the first element (e.g. head_count_kv per layer)
	}
	return nil, false
}

// isGGUF reports whether path starts with the GGUF magic.
func isGGUF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var m uint32
	return binary.Read(f, binary.LittleEndian, &m) == nil && m == ggufMagic
}
