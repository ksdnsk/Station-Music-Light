// Luna oneshot. No runtime credentials or arbitrary paths enter the log.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/ryysel/Station-Music-Light/internal/lightwire"
)

func exchange(path string, req lightwire.Request) lightwire.Reply {
	unavailable := lightwire.Reply{ID: req.ID, Status: 503}
	conn, err := net.DialTimeout("unix", path, 500*time.Millisecond)
	if err != nil {
		return unavailable
	}
	defer conn.Close()
	if conn.SetDeadline(time.Now().Add(5*time.Second)) != nil || json.NewEncoder(conn).Encode(req) != nil {
		return unavailable
	}
	raw, err := io.ReadAll(io.LimitReader(conn, lightwire.Limit+1))
	var result lightwire.Reply
	if err != nil || lightwire.Decode(raw, &result) != nil || result.ID != req.ID {
		return unavailable
	}
	return result
}

func main() {
	state := os.Getenv("LUNA_PLUGIN_STATE")
	var req lightwire.Request
	if len(os.Args) != 2 || len(os.Args[1]) > lightwire.Limit || state == "" ||
		lightwire.Decode([]byte(os.Args[1]), &req) != nil || !lightwire.ValidID(req.ID) {
		os.Exit(2)
	}
	reply := exchange(lightwire.Socket(state), req)
	raw, err := json.Marshal(reply)
	if err != nil {
		os.Exit(1)
	}
	fmt.Printf("\n%s%s\n", lightwire.LogPrefix, base64.StdEncoding.EncodeToString(raw))
}
