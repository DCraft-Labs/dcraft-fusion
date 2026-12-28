package stem

import (
	"bufio"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestAgainstPostgres compares both with the rules that PostgreSQL has, over many words.
// STEM_TEST is the address of a database, STEM_WORDS a file with one word per line.
func TestAgainstPostgres(t *testing.T) {
	address, file := os.Getenv("STEM_TEST"), os.Getenv("STEM_WORDS")
	if address == "" || file == "" {
		t.Skip("STEM_TEST and STEM_WORDS are not set")
	}
	ctx := context.Background()
	db, err := pgx.Connect(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var words []string
	for in := bufio.NewScanner(f); in.Scan(); {
		words = append(words, strings.ToLower(in.Text()))
	}
	var german []string
	for _, a := range strings.Fields(germanWords) {
		for _, b := range append([]string{""}, strings.Fields("e en er ern es em s st est ung ungen lich liche licher keit heit heiten ig ige igkeit igung isch ische end ende nis nisse nissen erin erinnen ln et eten te")...) {
			german = append(german, a+b)
		}
	}
	for _, c := range []struct {
		language string
		words    []string
		stem     func(string) string
		least    float64
	}{{"english", words, English, 0.999}, {"german", german, German, 0.98}} {
		if _, err := db.Exec(ctx, "CREATE TEMP TABLE IF NOT EXISTS t (x int); DROP TEXT SEARCH DICTIONARY IF EXISTS plain_"+c.language+"; CREATE TEXT SEARCH DICTIONARY plain_"+c.language+" (TEMPLATE = snowball, Language = "+c.language+")"); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query(ctx, "SELECT w, (ts_lexize('plain_"+c.language+"', w))[1] FROM unnest($1::text[]) w", c.words)
		if err != nil {
			t.Fatal(err)
		}
		n, same, shown := 0, 0, 0
		var w, want string
		_, err = pgx.ForEachRow(rows, []any{&w, &want}, func() error {
			if n++; c.stem(w) == want {
				same++
			} else if shown < 60 {
				shown++
				t.Logf("%s: %s -> %s, PostgreSQL has %s", c.language, w, c.stem(w), want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d of %d are the same", c.language, same, n)
		if float64(same) < c.least*float64(n) {
			t.Errorf("%s: too many differ", c.language)
		}
	}
}

const germanWords = `rechnung vertrag kunde bestell liefer zahl konto bank baum bäum baeum häus haus maus mäus strass straß groß gross schön schoen
frei sicher wahr mög moeg arbeit arbeiter lehrer lehr freund feind kind buch büch schreib lauf läuf kauf käuf verkauf system prüf pruef bericht
zeugnis ergeb geheim erlaub quell quelle bequem steuer feuer neu treu bauer mauer frau auto daten datei speicher server person personen lösch
kündig vollständig ständig jähr jahr monat woch tag täg technik physik musik politik krit theor akadem elektr organis verwalt wirtschaft wissen
gesellschaft versicher mitglied vorstand geschäft büro büros foto handel handl wechsel wechs wandel samml regel regl artikel titel mitt`
