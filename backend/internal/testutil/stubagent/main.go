// Command stubagent is a scripted stand-in for an AI agent, used by the
// session host's example tests. It prints "stub ready", then reads commands
// line by line from its terminal:
//
//	print N        print N numbered lines of 100 bytes
//	bulk N         write N bytes of output as fast as possible
//	ping X         print "pong X"
//	osc            print an OSC 9 desktop notification
//	hook EVENT     send EVENT to the session host as the hook reporter does
//	exit N         exit with code N
//	anything else  print "echo: <line>"
//
// STUB_SOURCE sets the hook source (default claude). STUB_QUIET=1 skips the
// ready line.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/hook"
)

func dialUnix(addr string, d time.Duration) (net.Conn, error) {
	return net.DialTimeout("unix", addr, d)
}

func main() {
	if os.Getenv("STUB_QUIET") != "1" {
		fmt.Print("stub ready\r\n")
	}
	w := bufio.NewWriterSize(os.Stdout, 64<<10)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		cmd, arg, _ := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		n, _ := strconv.Atoi(arg)
		switch cmd {
		case "print":
			for i := range n {
				fmt.Fprintf(w, "line %06d %s\r\n", i, strings.Repeat("x", 87))
			}
		case "bulk":
			chunk := bytes.Repeat([]byte("0123456789abcdef"), 4096)
			for n > 0 {
				k := min(n, len(chunk))
				w.Write(chunk[:k])
				n -= k
			}
		case "ping":
			fmt.Fprintf(w, "pong %s\r\n", arg)
		case "osc":
			w.WriteString("\x1b]9;stub needs approval\a")
		case "hook":
			src := os.Getenv("STUB_SOURCE")
			if src == "" {
				src = "claude"
			}
			ev, err := hook.Event(src, arg, []byte(`{"stub":true}`))
			if err == nil {
				err = hook.Send(dialUnix, os.Getenv("AW_HOST_ADDR"), ev)
			}
			if err != nil {
				fmt.Fprintf(w, "hook error: %v\r\n", err)
			} else {
				fmt.Fprintf(w, "hook sent %s\r\n", arg)
			}
		case "exit":
			w.Flush()
			os.Exit(n)
		case "":
		default:
			fmt.Fprintf(w, "echo: %s\r\n", sc.Text())
		}
		w.Flush()
	}
}
