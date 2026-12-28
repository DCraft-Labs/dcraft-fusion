package main

// ParseTasks puts messages into one batch.
func ParseTasks(raws []string) (map[string]*TableBatch, bool, error) {
	b := newBatch()
	for _, raw := range raws {
		if err := b.Add("0-1", raw); err != nil {
			return nil, false, err
		}
	}
	return b.Tables, b.SnapshotComplete, nil
}
