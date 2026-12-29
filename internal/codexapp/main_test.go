package codexapp

import (
	"fmt"
	"net"
	"os"
	"testing"

	"github.com/blackpaw-studio/leo/internal/testenv"
)

// orphanEnv makes the re-executed test binary stand in for an app-server that
// outlived its wrapper: it serves that socket until killed.
const orphanEnv = "CODEXAPP_TEST_ORPHAN"

func TestMain(m *testing.M) {
	if socket := os.Getenv(orphanEnv); socket != "" {
		serveOrphan(socket)
		os.Exit(1)
	}
	os.Exit(testenv.Main(m))
}

func serveOrphan(socket string) {
	ln, err := net.Listen("unix", socket)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return
	}
	fmt.Println("ready")
	var held []net.Conn
	for {
		conn, err := ln.Accept()
		if err != nil {
			fmt.Fprintln(os.Stderr, err, len(held))
			return
		}
		held = append(held, conn)
	}
}
