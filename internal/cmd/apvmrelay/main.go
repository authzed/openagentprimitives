// apvmrelay runs only in the trusted persistent cluster VM. It forwards opaque
// TLS bytes to CID_HOST port 5053; no configuration can select another target.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	address, err := relayListenAddress()
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		<-ctx.Done()
		if err := listener.Close(); err != nil {
			log.Print(err)
		}
	}()
	slots := make(chan struct{}, 16)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Fatal(err)
		}
		select {
		case slots <- struct{}{}:
		default:
			if err := conn.Close(); err != nil {
				log.Print(err)
			}
			continue
		}
		go func() {
			defer func() { <-slots }()
			callCtx, stop := context.WithTimeout(ctx, 610*time.Second)
			defer stop()
			peer, err := dialHost(callCtx)
			if err != nil {
				log.Printf("host bridge unavailable: %v", err)
				if err := conn.Close(); err != nil {
					log.Print(err)
				}
				return
			}
			if err := forward(callCtx, conn, peer); err != nil {
				log.Printf("bridge transport closed: %v", err)
			}
		}()
	}
}
func forward(ctx context.Context, a, b io.ReadWriteCloser) error {
	done := make(chan error, 2)
	go func() { _, err := io.Copy(a, b); done <- err }()
	go func() { _, err := io.Copy(b, a); done <- err }()
	var first error
	select {
	case first = <-done:
	case <-ctx.Done():
		first = ctx.Err()
	}
	closeErr := errors.Join(a.Close(), b.Close())
	// Closing both ends releases blocked copies. No message is parsed or replayed.
	return errors.Join(first, closeErr)
}

func relayListenAddress() (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("apvmrelay only runs inside the trusted Linux persistent cluster VM")
	}
	return ":5053", nil
}
