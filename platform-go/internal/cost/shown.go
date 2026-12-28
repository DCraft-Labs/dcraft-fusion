package cost

// Shown is a query as it can be shown to people: without comments and without the values in it, which
// can be personal data. shape is the same for queries that differ only in their values, exact only for
// the same query. ok is false when the text could not be read; then nothing of it may be shown.
func Shown(engine, sql string) (shape, exact string, allColumns, ok bool) {
	tokens, ok := tokenize(sql, syntaxOf(engine))
	if !ok || len(tokens) == 0 {
		return "", "", false, false
	}
	shape, _ = shapeOf(tokens)
	for i, t := range tokens {
		if t.is("select") && i+1 < len(tokens) && tokens[i+1].is("*") {
			allColumns = true
		}
	}
	return shape, exactPrint(tokens), allColumns, true
}
