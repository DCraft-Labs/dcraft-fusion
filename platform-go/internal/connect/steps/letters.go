package steps

// DuckDB gives ß a capital letter, unlike Go. TestEveryLetter checks every letter against DuckDB.
func caseDifferences() (upper, lower map[rune]rune) {
	return map[rune]rune{0xDF: 0x1E9E}, nil
}
