package usagejournal

// Windows does not support FlushFileBuffers on directory handles. File data
// is flushed before the same-volume rename; production runs on Linux volumes.
func syncDirectory(string) error { return nil }
