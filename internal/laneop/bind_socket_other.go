//go:build !linux

package laneop

import (
	"context"
	"io"
)

type BindSocketReply struct {
	Ticket string `json:"ticket,omitempty"`
	Label  string `json:"label,omitempty"`
	Error  string `json:"error,omitempty"`
}

var ErrBindPIDFDUnsupported = ErrBindTicket

func BindSocketPath(dir string) string { return "" }

func NewBindProver(Exec) func(context.Context, int) (BindFacts, error) {
	return func(context.Context, int) (BindFacts, error) { return BindFacts{}, ErrBindTicket }
}

func ServeBindTickets(context.Context, string, *BindTickets, func(context.Context, int) (BindFacts, error), func(string, ...any)) error {
	return ErrBindTicket
}

func DialBindTicket(context.Context, string) (BindSocketReply, io.Closer, error) {
	return BindSocketReply{}, nil, ErrBindTicket
}
