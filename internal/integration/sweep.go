package integration

import (
	"context"
	"errors"
)

func (g *GitHub) Sweep(ctx context.Context) error {
	if g.project.Integration.Strategy != "merge" {
		return errors.New("integration sweep requires the merge strategy")
	}
	base, _, err := g.base(ctx)
	if err != nil {
		return err
	}
	pulls, err := g.roster(ctx, base, nil)
	if err != nil {
		return err
	}
	for _, pull := range pulls {
		if _, err := g.Merge(ctx, pull.Number, pull.Head); err != nil && !errors.Is(err, ErrNotReady) {
			return err
		}
	}
	return nil
}
