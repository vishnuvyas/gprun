package pkg

import (
	"errors"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
)

// WasmInfo is a cheap static summary of a wasm module for runtime estimation (DIST.md section 15):
// section sizes and counts, the imports from the "gpu" module, the memory limits and which
// post-MVP instruction families the code uses. It is read from the section headers and one linear
// scan of the code section: nothing is compiled or run.
type WasmInfo struct {
	Funcs          int      // defined + imported functions
	ImportedFuncs  int      // functions imported from any module
	GPUImports     []string // names imported from module "gpu", sorted, without duplicates
	CodeBytes      int      // size of the code section
	DataBytes      int      // size of the data section
	MemoryMinPages uint32   // first memory (defined or imported)
	MemoryMaxPages uint32   // 0 = no maximum declared
	HasMemory      bool
	SIMD           bool // any 0xFD (v128) instruction
	BulkMemory     bool // memory.copy/fill/init, data.drop, table.* bulk operations
	Atomics        bool // any 0xFE (threads) instruction
	CodeScanned    bool // the whole code section was walked (false: an unknown opcode stopped the scan, flags may be incomplete)
}

// SummarizeWasm reads the structure of a wasm binary.
func SummarizeWasm(wasm []byte) (*WasmInfo, error) {
	if len(wasm) < 8 || string(wasm[:4]) != "\x00asm" {
		return nil, errors.New("not a wasm binary")
	}
	info := &WasmInfo{}
	gpu := map[string]bool{}
	r := &wasmReader{b: wasm, p: 8}
	definedFuncs := 0
	for r.p < len(r.b) {
		id := r.byte()
		size := r.u32()
		if r.err != nil {
			return nil, r.err
		}
		end := r.p + int(size)
		if int(size) < 0 || end > len(r.b) || end < r.p {
			return nil, errors.New("truncated wasm section")
		}
		switch id {
		case 2: // import
			n := r.u32()
			for i := uint32(0); i < n && r.err == nil; i++ {
				mod := r.name()
				field := r.name()
				switch kind := r.byte(); kind {
				case 0:
					r.u32()
					info.ImportedFuncs++
					if mod == "gpu" {
						gpu[field] = true
					}
				case 1:
					r.byte()
					r.limits()
				case 2:
					flag, min, max := r.limitsVals()
					if !info.HasMemory {
						info.HasMemory, info.MemoryMinPages = true, min
						if flag&1 != 0 {
							info.MemoryMaxPages = max
						}
					}
				case 3:
					r.byte()
					r.byte()
				case 4:
					r.byte()
					r.u32()
				default:
					return nil, errors.New("unknown wasm import kind")
				}
			}
		case 3: // function
			definedFuncs = int(r.u32())
		case 5: // memory
			n := r.u32()
			for i := uint32(0); i < n && r.err == nil; i++ {
				flag, min, max := r.limitsVals()
				if !info.HasMemory {
					info.HasMemory, info.MemoryMinPages = true, min
					if flag&1 != 0 {
						info.MemoryMaxPages = max
					}
				}
			}
		case 10: // code
			info.CodeBytes = int(size)
			info.scanCode(wasm[r.p:end])
		case 11: // data
			info.DataBytes = int(size)
		}
		if r.err != nil {
			return nil, r.err
		}
		r.p = end
	}
	info.Funcs = info.ImportedFuncs + definedFuncs
	for n := range gpu {
		info.GPUImports = append(info.GPUImports, n)
	}
	sort.Strings(info.GPUImports)
	return info, nil
}

func (r *wasmReader) limitsVals() (flag byte, min, max uint32) {
	flag = r.byte()
	min = r.u32()
	if flag&1 != 0 {
		max = r.u32()
	}
	return
}

// scanCode walks the instructions of a code section (function count, then size-prefixed bodies)
// looking for SIMD, bulk-memory and atomic instructions. It decodes every immediate so a byte that
// merely looks like a prefix inside an operand is not mistaken for an opcode.
func (info *WasmInfo) scanCode(code []byte) {
	r := &wasmReader{b: code}
	nfn := r.u32()
	for i := uint32(0); i < nfn && r.err == nil; i++ {
		size := int(r.u32())
		if r.err != nil || size < 0 || r.p+size > len(code) {
			return
		}
		body := &wasmReader{b: code[:r.p+size], p: r.p}
		// locals: vec of (count, valtype)
		nl := body.u32()
		for k := uint32(0); k < nl && body.err == nil; k++ {
			body.u32()
			body.byte()
		}
		if !info.scanBody(body) {
			return
		}
		r.p += size
	}
	info.CodeScanned = r.err == nil
}

// scanBody walks one function body; false = stopped at something it does not understand.
func (info *WasmInfo) scanBody(r *wasmReader) bool {
	for r.p < len(r.b) && r.err == nil {
		op := r.byte()
		switch {
		case op == 0x02 || op == 0x03 || op == 0x04 || op == 0x06: // block loop if try: blocktype (s33)
			r.s64()
		case op == 0x0C || op == 0x0D || op == 0x10 || op == 0x12 || op == 0x08 || op == 0x09 || op == 0x18 || op == 0x07:
			r.u32()
		case op == 0x0E: // br_table
			n := r.u32()
			for k := uint32(0); k <= n && r.err == nil; k++ {
				r.u32()
			}
		case op == 0x11 || op == 0x13: // call_indirect, return_call_indirect
			r.u32()
			r.u32()
		case op == 0x1C: // select t*
			n := r.u32()
			for k := uint32(0); k < n && r.err == nil; k++ {
				r.byte()
			}
		case op >= 0x20 && op <= 0x26: // local/global/table get/set/tee
			r.u32()
		case op >= 0x28 && op <= 0x3E: // loads and stores
			r.memarg()
		case op == 0x3F || op == 0x40: // memory.size / grow
			r.u32()
		case op == 0x41 || op == 0x42: // i32.const / i64.const (signed LEB)
			r.s64()
		case op == 0x43:
			r.skip(4)
		case op == 0x44:
			r.skip(8)
		case op == 0xD0: // ref.null
			r.byte()
		case op == 0xD2: // ref.func
			r.u32()
		case op == 0xFC:
			sub := r.u32()
			switch {
			case sub <= 7: // saturating truncation
			case sub == 8: // memory.init
				r.u32()
				r.byte()
				info.BulkMemory = true
			case sub == 9 || sub == 13: // data.drop, elem.drop
				r.u32()
				info.BulkMemory = true
			case sub == 10: // memory.copy
				r.byte()
				r.byte()
				info.BulkMemory = true
			case sub == 11: // memory.fill
				r.byte()
				info.BulkMemory = true
			case sub == 12 || sub == 14: // table.init, table.copy
				r.u32()
				r.u32()
				info.BulkMemory = true
			case sub >= 15 && sub <= 17: // table.grow/size/fill
				r.u32()
				info.BulkMemory = true
			default:
				return false
			}
		case op == 0xFD:
			info.SIMD = true
			sub := r.u32()
			switch {
			case sub <= 11 || sub == 92 || sub == 93:
				r.memarg()
			case sub >= 84 && sub <= 91:
				r.memarg()
				r.byte()
			case sub == 12 || sub == 13:
				r.skip(16)
			case sub >= 21 && sub <= 34:
				r.byte()
			}
		case op == 0xFE:
			info.Atomics = true
			sub := r.u32()
			if sub == 3 { // atomic.fence
				r.byte()
			} else {
				r.memarg()
			}
		case op <= 0xC4 || op == 0xD1:
			// no immediates (control, parametric, numeric); reserved opcodes land here too and are
			// harmless for this summary
		default:
			return false
		}
	}
	return r.err == nil
}

func (r *wasmReader) memarg() {
	align := r.u32()
	if align&(1<<6) != 0 { // multi-memory: explicit memory index
		r.u32()
	}
	r.u32() // offset (u32 for memory32; LEB is decoded loosely)
}

func (r *wasmReader) skip(n int) {
	if r.err != nil || r.p+n > len(r.b) {
		r.err = errors.New("truncated wasm")
		return
	}
	r.p += n
}

// s64 reads a signed LEB128 (up to 10 bytes), enough for blocktypes, i32 and i64 constants.
func (r *wasmReader) s64() {
	for i := 0; i < 10; i++ {
		c := r.byte()
		if r.err != nil {
			return
		}
		if c&0x80 == 0 {
			return
		}
	}
	r.err = errors.New("bad wasm integer")
}

// ---- package-level static features ----

// ShaderInfo summarizes the WGSL sources shipped in a package.
type ShaderInfo struct {
	Count                   int
	Bytes                   int
	MaxWorkgroupInvocations int // largest product of @workgroup_size(x[, y[, z]]) with literal sizes, 0 = none found
}

var workgroupRE = regexp.MustCompile(`@workgroup_size\(\s*(\d+)\s*(?:,\s*(\d+)\s*)?(?:,\s*(\d+)\s*)?,?\s*\)`)

// Shaders counts the *.wgsl files of the package and finds the largest literal workgroup size. It
// only reads files already in memory; pipeline-overridable sizes (constants) are not resolved.
func (p *Package) Shaders() ShaderInfo {
	var si ShaderInfo
	for _, name := range p.Files {
		if len(name) < 5 || name[len(name)-5:] != ".wgsl" {
			continue
		}
		data, err := fs.ReadFile(p.FS, name)
		if err != nil {
			continue
		}
		si.Count++
		si.Bytes += len(data)
		for _, m := range workgroupRE.FindAllSubmatch(data, -1) {
			prod := 1
			for _, g := range m[1:] {
				if len(g) == 0 {
					continue
				}
				v, err := strconv.Atoi(string(g))
				if err != nil || v <= 0 || v > 1<<16 {
					prod = 0
					break
				}
				prod *= v
			}
			if prod > si.MaxWorkgroupInvocations {
				si.MaxWorkgroupInvocations = prod
			}
		}
	}
	return si
}
