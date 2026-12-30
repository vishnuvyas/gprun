// memhog: allocates more memory than max_memory_pages allows; the Go runtime then dies with an
// out-of-memory error (wazero natively, the patched memory maximum in the browser).
package main

import "fmt"

func main() {
	fmt.Println("memhog: allocating 256 MiB with a 64 MiB limit")
	var keep [][]byte
	for i := 0; i < 256; i++ {
		b := make([]byte, 1<<20)
		for j := range b {
			b[j] = byte(i)
		}
		keep = append(keep, b)
	}
	fmt.Println("memhog: UNREACHABLE, allocated", len(keep), "MiB")
}
