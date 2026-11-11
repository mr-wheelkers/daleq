package awake

type system struct{}

// Hold runs caffeinate -i: no idle sleep, while the display may still sleep. It does not stop sleep when the lid
// closes on battery; nothing a user process can do does.
func (system) Hold(reason string) (Held, error) { return holdWhile("caffeinate", "-i") }
