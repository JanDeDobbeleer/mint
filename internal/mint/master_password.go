package mint

// passwordPrompter adapts a secretPrompter to the vault's Prompter.
type passwordPrompter struct{ secretPrompter }

func (p passwordPrompter) Password(message string) ([]byte, error) { return p.password(message) }
