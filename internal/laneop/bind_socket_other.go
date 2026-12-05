//go:build !linux

package laneop

import (
	"context"
	"io"
)

type BindSocketReply struct {
	Ticket string `json:"ticket"`
	Label  string `json:"label"`
}

func BindSocketPath(dir string) string { return "" }

func NewBindProver(Exec) func(context.Context, int) (BindFacts, error) {
	return func(context.Context, int) (BindFacts, error) { return BindFacts{}, ErrBindTicket }
}

func ServeBindTickets(context.Context, string, *BindTickets, func(context.Context, int) (BindFacts, error)) error {
	return ErrBindTicket
}

func DialBindTicket(context.Context, string) (BindSocketReply, io.Closer, error) {
	return BindSocketReply{}, nil, ErrBindTicket
}
