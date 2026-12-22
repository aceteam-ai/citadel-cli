package cirunner

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWSLHandoffKeepsJITInStdin(t *testing.T) {
	secret := "private-jit-config"
	called := false
	run := func(_ context.Context, args []string, input []byte) ([]byte, error) {
		called = true
		if !reflect.DeepEqual(args, wslRPCArgs()) || strings.Contains(strings.Join(args, " "), secret) {
			t.Fatalf("unsafe WSL argv: %v", args)
		}
		if !strings.Contains(string(input), secret) || input[len(input)-1] != '\n' {
			t.Fatal("JIT config did not travel in the bounded stdin request")
		}
		return []byte("{\"ok\":true}\n"), nil
	}
	resp, err := callWSLRPC(context.Background(), run, Request{Op: OpArm, Arm: &ArmRequest{JITConfig: NewSecret(secret)}})
	if err != nil || !resp.OK || !called {
		t.Fatalf("handoff failed: response=%+v err=%v called=%v", resp, err, called)
	}
}

func TestWSLHandoffRefusesMalformedAndOversizedReplies(t *testing.T) {
	for _, reply := range []string{"", "{}", "{bad}\n", "{}\n{}\n", strings.Repeat("x", maxHandoffMessage+2) + "\n"} {
		_, err := callWSLRPC(context.Background(), func(context.Context, []string, []byte) ([]byte, error) {
			return []byte(reply), nil
		}, Request{Op: OpStatus})
		if err == nil {
			t.Fatalf("accepted malformed reply of %d bytes", len(reply))
		}
	}
}

func TestWSLHandoffTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_, err := callWSLRPC(ctx, func(ctx context.Context, _ []string, _ []byte) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, Request{Op: OpStatus})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout or cancellation was not returned: %v", err)
	}
}

func TestWSLHandoffRejectsOversizedSecretAndRedactsProcessError(t *testing.T) {
	called := false
	_, err := callWSLRPC(context.Background(), func(context.Context, []string, []byte) ([]byte, error) {
		called = true
		return nil, nil
	}, Request{Op: OpArm, Arm: &ArmRequest{JITConfig: NewSecret(strings.Repeat("x", maxHandoffMessage+1))}})
	if err == nil || called {
		t.Fatalf("oversized request reached WSL: err=%v called=%v", err, called)
	}
	secret := "private-jit-config"
	_, err = callWSLRPC(context.Background(), func(context.Context, []string, []byte) ([]byte, error) {
		return nil, errors.New(secret)
	}, Request{Op: OpArm, Arm: &ArmRequest{JITConfig: NewSecret(secret)}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("process error disclosed request data: %v", err)
	}
}
