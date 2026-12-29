package gpu

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Adapter is one enumerated GPU adapter, before any device is opened on it.
type Adapter struct {
	Index int // position in the provider's enumeration: the stable id used for GPU slots
	Info  DeviceInfo
}

// IsSoftware reports whether the adapter is a CPU rasteriser (llvmpipe, WARP, ...) rather than a
// GPU. `--gpu-slots auto` does not give such adapters a slot.
func (a Adapter) IsSoftware() bool { return a.Info.DeviceType == "cpu" }

// Provider enumerates the machine's GPU adapters and opens a Device bound to exactly one of them.
// Workers use it to give every GPU slot its own adapter; tests substitute FakeProvider.
type Provider interface {
	// Adapters lists the adapters in a stable order (Index 0..n-1).
	Adapters() ([]Adapter, error)
	// Open creates a Device on the adapter with the given Index.
	Open(index int) (Device, error)
}

// WGPUProvider is the real provider (wgpu-native). In a CGO_ENABLED=0 build it lists nothing.
type WGPUProvider struct{}

func (WGPUProvider) Adapters() ([]Adapter, error)   { return ListWGPUAdapters() }
func (WGPUProvider) Open(index int) (Device, error) { return NewWGPUAt(index) }

// FuncProvider adapts a single "create the device" function (the pre-slot API) to a Provider
// with one adapter.
type FuncProvider func() (Device, error)

func (f FuncProvider) Adapters() ([]Adapter, error) { return []Adapter{{Index: 0}}, nil }
func (f FuncProvider) Open(index int) (Device, error) {
	if index != 0 {
		return nil, fmt.Errorf("gpu: no adapter with index %d", index)
	}
	return f()
}

// Selection says which adapters get a GPU slot: Auto (every non-software adapter), None, or an
// explicit list of adapter indices.
type Selection struct {
	Auto    bool
	Indices []int // explicit, in the order given; only meaningful when !Auto
}

// SelectAuto and SelectNone are the two named selections.
var (
	SelectAuto = Selection{Auto: true}
	SelectNone = Selection{}
)

// ParseSelection parses `auto`, `none` or a comma-separated list of adapter indices ("0,2").
// The empty string is auto.
func ParseSelection(s string) (Selection, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	switch s {
	case "", "auto":
		return SelectAuto, nil
	case "none", "off":
		return SelectNone, nil
	}
	var idx []int
	seen := map[int]bool{}
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return Selection{}, fmt.Errorf("want auto, none or adapter indices like 0,1; got %q", s)
		}
		if seen[n] {
			return Selection{}, fmt.Errorf("adapter %d listed twice", n)
		}
		seen[n] = true
		idx = append(idx, n)
	}
	return Selection{Indices: idx}, nil
}

func (s Selection) String() string {
	switch {
	case s.Auto:
		return "auto"
	case len(s.Indices) == 0:
		return "none"
	}
	parts := make([]string, len(s.Indices))
	for i, n := range s.Indices {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

// Pick returns the adapters that get a slot, ordered by index. Auto skips software adapters;
// explicit indices must all exist (an error names the missing one) and may name a software one.
func (s Selection) Pick(all []Adapter) ([]Adapter, error) {
	var out []Adapter
	switch {
	case s.Auto:
		for _, a := range all {
			if !a.IsSoftware() {
				out = append(out, a)
			}
		}
	default:
		byIdx := map[int]Adapter{}
		for _, a := range all {
			byIdx[a.Index] = a
		}
		for _, n := range s.Indices {
			a, ok := byIdx[n]
			if !ok {
				return nil, fmt.Errorf("gpu adapter %d does not exist (%d adapter(s) found)", n, len(all))
			}
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out, nil
}
