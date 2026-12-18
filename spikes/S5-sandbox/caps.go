//go:build linux

package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"
)

// burn spins every core for -secs seconds.
func burn(argv []string) {
	fs := flag.NewFlagSet("burn", flag.ExitOnError)
	secs := fs.Int("secs", 20, "seconds")
	_ = fs.Parse(argv)
	n := runtime.NumCPU()
	stop := time.Now().Add(time.Duration(*secs) * time.Second)
	done := make(chan uint64)
	for i := 0; i < n; i++ {
		go func() {
			var x uint64
			for time.Now().Before(stop) {
				for j := 0; j < 1e6; j++ {
					x = x*6364136223846793005 + 1
				}
			}
			done <- x
		}()
	}
	for i := 0; i < n; i++ {
		<-done
	}
	fmt.Println("burn done")
}

// balloon allocates and touches memory in 64 MiB steps until -mib or death.
func balloon(argv []string) {
	fs := flag.NewFlagSet("balloon", flag.ExitOnError)
	limit := fs.Int("mib", 8192, "stop after this many MiB")
	_ = fs.Parse(argv)
	var keep [][]byte
	for got := 64; got <= *limit; got += 64 {
		b := make([]byte, 64<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		keep = append(keep, b)
		fmt.Fprintf(os.Stdout, "allocated %d MiB\n", got)
	}
	fmt.Println("balloon finished without being stopped")
}
