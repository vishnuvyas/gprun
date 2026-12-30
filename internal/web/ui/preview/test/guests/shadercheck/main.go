// shadercheck: compiles /in/probe.wgsl and creates a compute pipeline for every entry point named in its
// first line ("// entries: a,b,c", default "main"). Fail-fast stops the guest at the first GPU error, so a
// probe either prints "PROBE OK" or the run fails with the compiler's message: used to compare WGSL
// acceptance between wgpu-native/naga (native host) and the browser's Tint.
package main

import (
	"fmt"
	"os"
	"strings"

	"gpurun/guest/gpu"
)

func main() {
	b, err := os.ReadFile("/in/probe.wgsl")
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(3)
	}
	src := string(b)
	entries := []string{"main"}
	if first, _, _ := strings.Cut(src, "\n"); strings.HasPrefix(first, "// entries:") {
		entries = nil
		for _, e := range strings.Split(strings.TrimPrefix(first, "// entries:"), ",") {
			entries = append(entries, strings.TrimSpace(e))
		}
	}
	sh, err := gpu.NewShader(src)
	if err != nil {
		fmt.Println("guest saw error:", err)
		return
	}
	for _, e := range entries {
		if _, err := gpu.NewPipeline(sh, e); err != nil {
			fmt.Println("guest saw error:", err)
			return
		}
	}
	fmt.Println("PROBE OK", strings.Join(entries, ","))
}
