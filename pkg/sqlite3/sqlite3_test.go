package sqlite3

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/glebarez/go-sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const table = "CREATE TABLE 'Packages' (hnum INTEGER PRIMARY KEY AUTOINCREMENT, blob BLOB NOT NULL)"

// query runs the statements on the database at name, and returns the blobs of
// the last one.
func query(t *testing.T, name string, statements ...string) []string {
	db, err := sql.Open("sqlite", name)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1) // the page size belongs to a connection
	last := len(statements) - 1
	for _, s := range append([]string{"PRAGMA synchronous = OFF"}, statements[:last]...) {
		_, err = db.Exec(s)
		require.NoError(t, err)
	}
	rows, err := db.Query(statements[last])
	require.NoError(t, err)
	defer rows.Close()
	var blobs []string
	for rows.Next() {
		var blob string
		require.NoError(t, rows.Scan(&blob))
		blobs = append(blobs, blob)
	}
	require.NoError(t, rows.Err())
	return blobs
}

// read returns the blobs that Read gives before an error, and that error.
func read(t *testing.T, name string) (blobs []string, err error) {
	db, err := Open(name)
	require.NoError(t, err)
	defer db.Close()
	for e := range db.Read() {
		require.NoError(t, err, "an entry follows the error")
		if err = e.Err; err == nil {
			blobs = append(blobs, string(e.Value))
		}
	}
	return blobs, err
}

func TestRead(t *testing.T) {
	const rows = "; INSERT INTO Packages(blob) VALUES ('one'), ('two')"
	tests := []struct {
		name    string
		schema  string
		want    []string
		wantErr string
	}{
		{
			name:   "table",
			schema: table + rows,
			want:   []string{"one", "two"},
		},
		{
			name:   "empty table",
			schema: table,
		},
		{
			name:   "table among others",
			schema: "CREATE TABLE a (b); CREATE INDEX i ON a(b); " + table + "; CREATE VIEW v AS SELECT * FROM Packages" + rows,
			want:   []string{"one", "two"},
		},
		{
			name:    "view",
			schema:  "CREATE VIEW Packages(hnum, blob) AS SELECT 1, 'one'",
			wantErr: "no table Packages",
		},
		{
			name:    "virtual table",
			schema:  "CREATE VIRTUAL TABLE Packages USING fts5(blob); INSERT INTO Packages(blob) VALUES ('one')",
			wantErr: "no table Packages",
		},
		{
			name:    "generated blobs",
			schema:  "CREATE TABLE Packages (hnum INTEGER PRIMARY KEY, blob BLOB AS (zeroblob(9))); INSERT INTO Packages(hnum) VALUES (1)",
			wantErr: "a row of Packages has no blob",
		},
		{
			name:    "table without row IDs",
			schema:  "CREATE TABLE Packages (hnum INTEGER PRIMARY KEY, blob BLOB) WITHOUT ROWID",
			wantErr: "page 2 of type 10 in a table",
		},
		{
			name:    "no table",
			schema:  "CREATE TABLE Other (hnum INTEGER PRIMARY KEY, blob BLOB)",
			wantErr: "no table Packages",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
			query(t, name, tt.schema, "SELECT 1")
			got, err := read(t, name)
			assert.Equal(t, tt.want, got)
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestRead_sizes compares Read with SQLite on blobs of the sizes around those
// that take one more overflow page.
func TestRead_sizes(t *testing.T) {
	for pageSize := 512; pageSize <= 65536; pageSize *= 2 {
		t.Run(fmt.Sprint(pageSize), func(t *testing.T) {
			statements := []string{fmt.Sprintf("PRAGMA page_size = %d", pageSize), table}
			for pages := range 4 {
				statements = append(statements, fmt.Sprintf(
					`WITH RECURSIVE sizes(n) AS (SELECT %d UNION ALL SELECT n+1 FROM sizes WHERE n < %d)
					INSERT INTO Packages(blob) SELECT randomblob(n) FROM sizes`,
					max(0, pages*pageSize-60), max(20, pages*pageSize-30)))
			}
			name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
			want := query(t, name, append(statements,
				// Leave holes in the row IDs and in the pages.
				"DELETE FROM Packages WHERE hnum % 7 = 0",
				"SELECT blob FROM Packages")...)
			require.Equal(t, 98, len(want))
			got, err := read(t, name)
			require.NoError(t, err)
			require.True(t, slices.Equal(want, got), "read %d blobs", len(got))
		})
	}
}

// TestRead_integers reads rows whose table has a root page above 127, which
// takes two bytes, and row IDs of up to nine bytes.
func TestRead_integers(t *testing.T) {
	var tables strings.Builder
	for i := range 300 {
		fmt.Fprintf(&tables, "CREATE TABLE t%d(a); ", i)
	}
	name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
	want := query(t, name, "PRAGMA page_size = 512", "BEGIN; "+tables.String()+table+"; COMMIT",
		"INSERT INTO Packages(hnum, blob) VALUES (-1, 'minus'), (1, 'one'), (300, 'three hundred')",
		"SELECT blob FROM Packages")
	require.Len(t, want, 3)
	got, err := read(t, name)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// TestRead_columns reads a blob beside integers of each size.
func TestRead_columns(t *testing.T) {
	name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
	want := query(t, name, "CREATE TABLE Packages (a, blob, c, d, e, f)",
		`INSERT INTO Packages VALUES (NULL, 'null', 1, 2, 3, 4), (0, 'zero', 1, 2, 3, 4), (1, 'one', 1, 2, 3, 4),
			(1<<6, '1 byte', 1, 2, 3, 4), (1<<14, '2 bytes', 1, 2, 3, 4), (1<<22, '3 bytes', 1, 2, 3, 4),
			(1<<30, '4 bytes', 1, 2, 3, 4), (1<<46, '6 bytes', 1, 2, 3, 4), (1<<62, '8 bytes', 1, 2, 3, 4),
			(0.5, 'real', 1, 2, 3, 4), ('text', 'text', 1, 2, 3, 4)`,
		"SELECT blob FROM Packages")
	require.Len(t, want, 11)
	got, err := read(t, name)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// TestRead_log checks that Read leaves out the write-ahead log of the file.
func TestRead_log(t *testing.T) {
	name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
	query(t, name, "PRAGMA journal_mode = WAL", table, "INSERT INTO Packages(blob) VALUES ('one')", "SELECT 1")
	db, err := sql.Open("sqlite", name)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO Packages(blob) VALUES ('two')")
	require.NoError(t, err)
	fi, err := os.Stat(name + "-wal")
	require.NoError(t, err)
	require.NotZero(t, fi.Size())
	got, err := read(t, name)
	require.NoError(t, err)
	assert.Equal(t, []string{"one"}, got)
}

const pageSize = 512

// file writes a database of the given pages, after a first page that puts the
// root of the table Packages at page 2, and returns its path.
func file(t *testing.T, pages ...[]byte) string {
	schema := row("\x17\x1d\x1d\x01\x0d", "tablePackagesPackages\x02")
	first := make([]byte, pageSize)
	copy(first, SQLite3_HeaderMagic)
	binary.BigEndian.PutUint16(first[16:], pageSize)
	copy(first[headerSize:], leaf(0)[:8])
	binary.BigEndian.PutUint16(first[headerSize+3:], 1)
	binary.BigEndian.PutUint16(first[headerSize+8:], 400)
	copy(first[400:], schema)
	name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
	require.NoError(t, os.WriteFile(name, slices.Concat(append([][]byte{first}, pages...)...), 0o600))
	return name
}

// row returns the cell of a row whose columns have the given types and values.
func row(types, values string) []byte {
	return fmt.Appendf(nil, "%c\x01%c%s%s", 1+len(types)+len(values), 1+len(types), types, values)
}

// leaf returns a leaf that holds n times the given cell, at offset 400.
func leaf(n int, cell ...byte) []byte {
	b := make([]byte, pageSize)
	b[0] = leafPage
	binary.BigEndian.PutUint16(b[3:], uint16(n))
	for i := range n {
		if 8+2*i+2 <= pageSize {
			binary.BigEndian.PutUint16(b[8+2*i:], 400)
		}
	}
	copy(b[400:], cell)
	return b
}

// interior returns an interior page that has the pages as its children.
func interior(pages ...uint32) []byte {
	b := make([]byte, pageSize)
	b[0] = interiorPage
	last := len(pages) - 1
	binary.BigEndian.PutUint16(b[3:], uint16(last))
	for i, no := range pages[:last] {
		off := pageSize - 5*(i+1)
		binary.BigEndian.PutUint16(b[12+2*i:], uint16(off))
		binary.BigEndian.PutUint32(b[off:], no)
	}
	binary.BigEndian.PutUint32(b[8:], pages[last])
	return b
}

// TestRead_pages checks Read on pages that SQLite would not write: it ends, with
// an error where they are malformed.
func TestRead_pages(t *testing.T) {
	one, two := row("\x00\x12", "one"), row("\x00\x12", "two")
	var ones []string // as many as fit in a leaf of 190 cells
	for range (pageSize - 8 - 2*190) / len(one) {
		ones = append(ones, "one")
	}
	// at returns a leaf of one cell, whose pointer is off.
	at := func(off uint16, cell ...byte) []byte {
		b := leaf(1, cell...)
		binary.BigEndian.PutUint16(b[8:], off)
		return b
	}
	// deep returns a table of n levels.
	deep := func(n uint32) [][]byte {
		var pages [][]byte
		for no := uint32(3); no < n+2; no++ {
			pages = append(pages, interior(no))
		}
		return append(pages, leaf(1, one...))
	}
	// long returns the cell of a row of 1055 bytes, 39 of them in the cell and
	// 508 in each of two overflow pages, the first of which is next.
	long := func(next byte) []byte {
		cell := append([]byte{0x88, 0x1f, 1, 3, 0, 12}, make([]byte, 36+3)...)
		return append(cell, next)
	}

	// last returns a leaf of one cell, which ends with the page.
	last := func(cell []byte) []byte {
		b := at(uint16(pageSize - len(cell)))
		copy(b[pageSize-len(cell):], cell)
		return b
	}

	tests := []struct {
		name    string
		pages   [][]byte
		want    []string
		wantErr string
	}{
		{
			name:  "two leaves",
			pages: [][]byte{interior(3, 4), leaf(1, one...), leaf(1, two...)},
			want:  []string{"one", "two"},
		},
		{
			name:  "20 levels",
			pages: deep(20),
			want:  []string{"one"},
		},
		{
			name:    "21 levels",
			pages:   deep(21),
			wantErr: "table too deep",
		},
		{
			name:    "no root",
			wantErr: "page 2 is outside the file",
		},
		{
			name:    "page zero",
			pages:   [][]byte{interior(0)},
			wantErr: "page 0 is outside the file",
		},
		{
			name:    "truncated page",
			pages:   [][]byte{interior(3, 4), leaf(1, one...), leaf(1, two...)[:pageSize-1]},
			want:    []string{"one"},
			wantErr: "page 4 is outside the file",
		},
		{
			name:    "root below itself",
			pages:   [][]byte{interior(2)},
			wantErr: "page 2 has two parents",
		},
		{
			name:    "leaf below two cells",
			pages:   [][]byte{interior(3, 3), leaf(1, one...)},
			want:    []string{"one"},
			wantErr: "page 3 has two parents",
		},
		{
			name:    "loop of overflow pages",
			pages:   [][]byte{leaf(1, long(3)...), append([]byte{0, 0, 0, 3}, make([]byte, pageSize-4)...)},
			wantErr: "page 3 has two parents",
		},
		{
			name:    "row without its overflow pages",
			pages:   [][]byte{leaf(1, long(0)...), make([]byte, pageSize)},
			wantErr: "page 0 is outside the file",
		},
		{
			name:    "cells past the page",
			pages:   [][]byte{leaf(253, one...)},
			wantErr: "253 cells end past page 2",
		},
		{
			name:    "cell past the page",
			pages:   [][]byte{at(pageSize - 3)},
			wantErr: "cell at offset 509 past page 2",
		},
		{
			name:    "empty row",
			pages:   [][]byte{at(pageSize - 4)},
			wantErr: "a row of Packages has no blob",
		},
		{
			name:    "row past the page",
			pages:   [][]byte{leaf(1, 111, 1)},
			wantErr: "row past the end of its page",
		},
		{
			name:    "row cut before the number of its overflow page",
			pages:   [][]byte{last(long(3)[:42]), make([]byte, pageSize), make([]byte, pageSize)},
			wantErr: "row past the end of its page",
		},
		{
			name:    "cells of one row",
			pages:   [][]byte{leaf(190, one...), make([]byte, 100*pageSize)},
			want:    ones,
			wantErr: "cells of page 2 overlap",
		},
		{
			name:    "row of 16 EiB",
			pages:   [][]byte{leaf(1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)},
			wantErr: "row of more than 268435520 bytes",
		},
		{
			name:    "row longer than the headers that rpm reads",
			pages:   [][]byte{leaf(1, 0x81, 0x80, 0x80, 0x80, 65)},
			wantErr: "row of more than 268435520 bytes",
		},
		{
			name:    "row header past its row",
			pages:   [][]byte{leaf(1, 3, 1, 4, 0, 12)},
			wantErr: "row header of 4 bytes in a row of 3",
		},
		{
			name:    "row header without its size",
			pages:   [][]byte{leaf(1, 3, 1, 0, 0, 12)},
			wantErr: "row header of 0 bytes in a row of 3",
		},
		{
			name:    "column past its row",
			pages:   [][]byte{leaf(1, row("\x00\x14", "one")...)},
			wantErr: "column of 4 bytes past the end of its row",
		},
		{
			name:    "row of one column",
			pages:   [][]byte{leaf(1, row("\x00", "")...)},
			wantErr: "a row of Packages has no blob",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := read(t, file(t, tt.pages...))
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestRead_reserved reads a row of 1,000 bytes in pages that reserve 32 bytes
// each. The rules of SQLite put 48 of them in the leaf.
func TestRead_reserved(t *testing.T) {
	const usable = pageSize - 32
	blob := strings.Repeat("b", 996)
	data := "\x04\x00\x8f\x54" + blob // columns: NULL, a blob of (2004-12)/2 bytes
	pages := [][]byte{leaf(1, slices.Concat([]byte{0x87, 0x68, 1}, []byte(data[:48]), []byte{0, 0, 0, 3})...)}
	for no, rest := byte(4), data[48:]; rest != ""; no++ {
		page := []byte(strings.Repeat("r", pageSize))
		n := copy(page[4:usable], rest)
		rest = rest[n:]
		copy(page, []byte{0, 0, 0, no})
		pages = append(pages, page)
	}
	require.Len(t, pages, 3)
	name := file(t, pages...)
	f, err := os.OpenFile(name, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{pageSize - usable}, 20)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	got, err := read(t, name)
	require.NoError(t, err)
	assert.Equal(t, []string{blob}, got)
}

// TestRead_full reads a leaf that its cells fill to the last byte: 42 cells of 10
// bytes, and as many pointers of 2 bytes, after a header of 8.
func TestRead_full(t *testing.T) {
	got, err := read(t, file(t, leaf(42, row("\x00\x16", "three")...)))
	require.NoError(t, err)
	assert.Len(t, got, 42)
}

func TestOpen(t *testing.T) {
	header := string(SQLite3_HeaderMagic)
	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{"empty", "", "binary read error: EOF"},
		{"short", "SQLite", "binary read error: unexpected EOF"},
		{"another format", strings.Repeat("a", 512), ErrorInvalidSQLite3.Error()},
		{"header alone", header, "invalid SQLite3 page size: 0, 0 usable"},
		{"odd page size", header + "\x02\x01", "invalid SQLite3 page size: 513, 513 usable"},
		{"small page size", header + "\x01\x00", "invalid SQLite3 page size: 256, 256 usable"},
		{"large reserved space", header + "\x02\x00\x00\x00\x21", "invalid SQLite3 page size: 512, 479 usable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
			require.NoError(t, os.WriteFile(name, []byte(tt.data), 0o600))
			_, err := Open(name)
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestWalk_limit(t *testing.T) {
	name := filepath.Join(t.TempDir(), "rpmdb.sqlite")
	query(t, name, table, "INSERT INTO Packages(blob) VALUES (zeroblob(1060))", "SELECT blob FROM Packages")
	db, err := Open(name)
	require.NoError(t, err)
	defer db.Close()

	var got []int
	add := func(header []byte) error {
		got = append(got, len(header))
		return nil
	}
	// The row takes 4 bytes beside the header.
	require.NoError(t, db.Walk(1060, add))
	assert.EqualError(t, db.Walk(1059, add), "header of more than 1059 bytes")
	assert.EqualError(t, db.Walk(1000, add), "header of more than 1000 bytes")
	assert.EqualError(t, db.Walk(999, add), "row of more than 1063 bytes")
	assert.EqualError(t, db.Walk(-1, add), "failed to read the schema: row of more than 64 bytes")
	assert.Equal(t, []int{1060}, got)

	// A row of 8 EiB, one byte more than an int64 counts.
	db, err = Open(file(t, leaf(1, 0xc0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0)))
	require.NoError(t, err)
	defer db.Close()
	assert.ErrorContains(t, db.Walk(math.MaxInt, add), "row of more than")
}
