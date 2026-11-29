package source

import (
	"context"
	"time"

	"github.com/JanDeDobbeleer/mint/internal/core"
)

type Batch struct {
	Events    []core.Event
	PollAfter time.Duration
}

type Source interface {
	Poll(context.Context) (Batch, error)
	Reply(context.Context, core.ThreadRef, core.Message) error
}
