package cirunner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"
)

// The same bound applies to the Unix handoff and the WSL stdin bridge.
const maxHandoffMessage = 1 << 20

const WSLHandoffSocket = "/run/citadel-ci/handoff.sock"

type wslRPCFunc func(context.Context, []string, []byte) ([]byte, error)

func wslRPCArgs() []string {
	return []string{"-d", CIDistro, "-u", "root", "--exec", "/usr/local/bin/citadel", "ci-runner", "rpc-stdin"}
}

// callWSLRPC keeps the request body off the command line. The launcher owns
// process-tree cleanup and bounds the captured response.
func callWSLRPC(ctx context.Context, run wslRPCFunc, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := encodeRequest(req)
	if err != nil {
		return Response{}, err
	}
	if len(data) > maxHandoffMessage {
		return Response{}, errors.New("handoff request too large")
	}
	data = append(data, '\n')
	defer clear(data)
	output, err := run(ctx, wslRPCArgs(), data)
	if ctx.Err() != nil {
		return Response{}, ctx.Err()
	}
	if err != nil {
		return Response{}, errors.New("WSL handoff failed")
	}
	if len(output) > maxHandoffMessage+1 || len(output) == 0 || output[len(output)-1] != '\n' || bytes.Contains(output[:len(output)-1], []byte{'\n'}) {
		return Response{}, fmt.Errorf("malformed WSL handoff reply")
	}
	return decodeResponse(output[:len(output)-1])
}
