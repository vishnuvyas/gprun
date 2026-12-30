package main

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"sort"
	"strconv"
	"strings"

	"gpurun/internal/pb"
	"gpurun/internal/pkg"
)

// Runtime-estimate features (DIST.md section 15). Everything here is a size, a count or a hash:
// file contents never leave the machine for the estimator.

const maxNumericFeatures = 8

// etaOpts are the submitter's own statements about the runtime.
type etaOpts struct {
	ExpectedSeconds float64 // --expected-duration
}

// buildEtaFeatures summarizes package p and the job spec (inputs already resolved to blob refs) for
// the server's estimator.
func buildEtaFeatures(p *pkg.Package, spec *pb.JobSpec, opts etaOpts) *pb.EtaFeatures {
	f := &pb.EtaFeatures{
		Version:        1,
		PackageName:    p.Manifest.Name,
		PackageVersion: p.Manifest.Version,
		WasmBytes:      uint64(len(p.Wasm)),
		CpuSlots:       spec.GetRequirements().GetCpuSlots(),
		Gpu:            spec.GetRequirements().GetGpu(),
	}
	sum := sha256.Sum256(p.Wasm)
	f.WasmSha256 = hex.EncodeToString(sum[:])
	if wi, err := pkg.SummarizeWasm(p.Wasm); err == nil {
		f.WasmFuncs = uint32(wi.Funcs)
		f.GpuImports = wi.GPUImports
		f.MemoryMinPages, f.MemoryMaxPages = wi.MemoryMinPages, wi.MemoryMaxPages
		f.Simd, f.BulkMemory, f.Atomics = wi.SIMD, wi.BulkMemory, wi.Atomics
	}
	sh := p.Shaders()
	f.ShaderCount, f.ShaderBytes, f.MaxWorkgroupInvocations = uint32(sh.Count), uint64(sh.Bytes), uint32(sh.MaxWorkgroupInvocations)

	f.InputCount = uint32(len(spec.GetInputs()))
	for _, in := range spec.GetInputs() {
		if in.GetBlob() == nil {
			f.InputsUnknownSize++ // a shared file we could not stat: no digest, no size
			continue
		}
		n := in.Blob.GetSize()
		f.InputBytes += n
		if in.GetShared() != nil {
			f.SharedInputBytes += n
		} else if in.GetLazy() == pb.LazyMode_LAZY_ON {
			f.LazyInputBytes += n
		}
	}
	f.ArgsHash = argsHash(spec.GetArgs())
	f.Numeric = numericFeatures(spec.GetParams(), spec.GetArgs())

	h := &pb.EtaHint{ExpectedSeconds: opts.ExpectedSeconds}
	if mh := p.Manifest.EtaHint; mh != nil {
		h.FixedSeconds, h.SecondsPerInputMib = mh.FixedSeconds, mh.SecondsPerInputMiB
	}
	if h.ExpectedSeconds > 0 || h.FixedSeconds > 0 || h.SecondsPerInputMib > 0 {
		f.Hint = h
	}
	return f
}

// argsHash identifies the guest arguments without sending them.
func argsHash(args []string) string {
	if len(args) == 0 {
		return ""
	}
	h := sha256.New()
	for _, a := range args {
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func parseNumber(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// numericFeatures picks the numeric --param values ("p.<key>") and numeric guest arguments
// ("a.<flag>" for `--flag 3` or `--flag=3`, "a<N>" for a bare number at position N) as regression
// features, at most maxNumericFeatures, params first.
func numericFeatures(params map[string]string, args []string) map[string]float64 {
	out := map[string]float64{}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v, ok := parseNumber(params[k]); ok && len(out) < maxNumericFeatures {
			out["p."+k] = v
		}
	}
	for i, a := range args {
		if len(out) >= maxNumericFeatures {
			break
		}
		if strings.HasPrefix(a, "-") && strings.Contains(a, "=") {
			flag, val, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
			if v, ok := parseNumber(val); ok && flag != "" {
				out["a."+flag] = v
			}
			continue
		}
		v, ok := parseNumber(a)
		if !ok {
			continue
		}
		key := "a" + strconv.Itoa(i)
		if i > 0 && strings.HasPrefix(args[i-1], "-") && !strings.Contains(args[i-1], "=") {
			if _, isNum := parseNumber(args[i-1]); !isNum { // "--steps 100", not "-5 3"
				key = "a." + strings.TrimLeft(args[i-1], "-")
			}
		}
		out[key] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
