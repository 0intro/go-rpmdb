package sqlite3

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"os"

	dbi "github.com/knqyf263/go-rpmdb/pkg/db"
	"golang.org/x/xerrors"
)

// SQLite3 reads the table Packages from the pages of a database file.
type SQLite3 struct {
	file     *os.File
	size     int64
	pageSize int
	usable   int // bytes of a page before its reserved space
}

var (
	// https://www.sqlite.org/fileformat.html
	SQLite3_HeaderMagic = []byte("SQLite format 3\x00")
	ErrorInvalidSQLite3 = xerrors.Errorf("invalid or unsupported SQLite3 format")
)

const (
	headerSize = 100 // of the database, at the start of its first page

	// Types of the pages of a table.
	interiorPage = 5
	leafPage     = 13

	maxDepth   = 20 // of a table, as in SQLite
	maxColumns = 5  // read from a row, as many as sqlite_schema has
	rowExtra   = 64 // more bytes than a row of Packages takes beside its blob
)

func Open(path string) (*SQLite3, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	db, err := newSQLite3(file)
	if err != nil {
		file.Close()
		return nil, err
	}
	return db, nil
}

func newSQLite3(file *os.File) (*SQLite3, error) {
	h := make([]byte, headerSize)
	if n, err := io.ReadFull(file, h); n < len(SQLite3_HeaderMagic) {
		return nil, xerrors.Errorf("binary read error: %w", err)
	}
	if !bytes.HasPrefix(h, SQLite3_HeaderMagic) {
		return nil, ErrorInvalidSQLite3
	}

	pageSize := int(binary.BigEndian.Uint16(h[16:]))
	if pageSize == 1 {
		pageSize = 1 << 16
	}
	usable := pageSize - int(h[20])
	if pageSize < 512 || pageSize&(pageSize-1) != 0 || usable < 480 {
		return nil, xerrors.Errorf("invalid SQLite3 page size: %d, %d usable", pageSize, usable)
	}

	info, err := file.Stat()
	if err != nil {
		return nil, xerrors.Errorf("failed to stat sqlite3: %w", err)
	}
	return &SQLite3{file: file, size: info.Size(), pageSize: pageSize, usable: usable}, nil
}

func (db *SQLite3) Close() error {
	return db.file.Close()
}

func (db *SQLite3) Read() <-chan dbi.Entry {
	return dbi.Read(db)
}

func (db *SQLite3) Walk(limit int, f func(header []byte) error) error {
	r := reader{
		SQLite3: db,
		limit:   min(uint64(max(limit, 0))+rowExtra, math.MaxInt),
		seen:    make(map[uint32]bool),
	}
	root, err := r.packages()
	if err != nil {
		return err
	}
	return r.table(root, 0, func(row [][]byte) error {
		// hnum, blob
		if len(row) < 2 {
			return xerrors.New("a row of Packages has no blob")
		}
		if len(row[1]) > limit {
			return xerrors.Errorf("header of more than %d bytes", limit)
		}
		return f(row[1])
	})
}

// reader reads each page of a database once.
type reader struct {
	*SQLite3
	limit uint64          // bytes of a row
	seen  map[uint32]bool // pages read
}

// packages returns the root page of the table Packages.
func (r *reader) packages() (uint32, error) {
	var root uint32
	err := r.table(1, 0, func(row [][]byte) error {
		// type, name, tbl_name, rootpage, sql
		if len(row) == 5 && string(row[0]) == "table" && string(row[1]) == "Packages" {
			root = 0
			for _, b := range row[3] {
				root = root<<8 | uint32(b)
			}
		}
		return nil
	})
	if err != nil {
		return 0, xerrors.Errorf("failed to read the schema: %w", err)
	}
	if root == 0 {
		return 0, xerrors.New("no table Packages")
	}
	return root, nil
}

// table calls f with the first columns of each row of the table, or of the part
// of a table, whose root is the page no.
func (r *reader) table(no uint32, depth int, f func([][]byte) error) error {
	if depth == maxDepth {
		return xerrors.New("table too deep")
	}
	page, err := r.page(no)
	if err != nil {
		return err
	}
	h := page
	if no == 1 {
		h = page[headerSize:]
	}
	cells := 8 // offset of the cell pointers
	switch h[0] {
	case interiorPage:
		cells = 12
	case leafPage:
	default:
		return xerrors.Errorf("page %d of type %d in a table", no, h[0])
	}
	n := int(binary.BigEndian.Uint16(h[3:]))
	if cells+2*n > len(h) {
		return xerrors.Errorf("%d cells end past page %d", n, no)
	}

	left := len(h) - cells - 2*n // bytes that the cells share
	for i := range n {
		off := int(binary.BigEndian.Uint16(h[cells+2*i:]))
		if off+4 > len(page) {
			return xerrors.Errorf("cell at offset %d past page %d", off, no)
		}
		if h[0] == interiorPage {
			err = r.table(binary.BigEndian.Uint32(page[off:]), depth+1, f)
		} else {
			var row [][]byte
			var size int
			if row, size, err = r.row(page[off:]); err == nil {
				if left -= size; left < 0 {
					return xerrors.Errorf("cells of page %d overlap", no)
				}
				err = f(row)
			}
		}
		if err != nil {
			return err
		}
	}
	if h[0] == interiorPage {
		return r.table(binary.BigEndian.Uint32(h[8:]), depth+1, f)
	}
	return nil
}

// page returns the usable bytes of the page no.
func (r *reader) page(no uint32) ([]byte, error) {
	if no == 0 || int64(no) > r.size/int64(r.pageSize) {
		return nil, xerrors.Errorf("page %d is outside the file", no)
	}
	if r.seen[no] {
		return nil, xerrors.Errorf("page %d has two parents", no)
	}
	r.seen[no] = true
	b := make([]byte, r.usable)
	if _, err := r.file.ReadAt(b, int64(no-1)*int64(r.pageSize)); err != nil {
		return nil, xerrors.Errorf("failed to read page %d: %w", no, err)
	}
	return b, nil
}

// row returns the first columns of the row at the start of cell, which lies in a
// leaf, and the bytes that the row takes there.
func (r *reader) row(cell []byte) ([][]byte, int, error) {
	size, rest := varint(cell)
	_, rest = varint(rest) // rowid
	if size > r.limit {
		return nil, 0, xerrors.Errorf("row of more than %d bytes", r.limit)
	}
	data, local, err := r.payload(rest, int(size))
	if err != nil {
		return nil, 0, err
	}
	local += len(cell) - len(rest)

	n, rest := varint(data)
	if n > uint64(len(data)) || int(n) < len(data)-len(rest) {
		return nil, 0, xerrors.Errorf("row header of %d bytes in a row of %d", n, len(data))
	}
	types, values := data[len(data)-len(rest):n], data[n:]
	var row [][]byte
	for len(types) > 0 && len(row) < maxColumns {
		var typ uint64
		typ, types = varint(types)
		n := columnSize(typ)
		if n > uint64(len(values)) {
			return nil, 0, xerrors.Errorf("column of %d bytes past the end of its row", n)
		}
		row = append(row, values[:n])
		values = values[n:]
	}
	return row, local, nil
}

// payload returns the size bytes of a row, which start in the cell of a leaf
// and go on in overflow pages, and the bytes that the cell takes.
func (r *reader) payload(cell []byte, size int) ([]byte, int, error) {
	// https://www.sqlite.org/fileformat.html#b_tree_pages gives the number of
	// bytes in the cell, where U is the usable size and P is size.
	local := size
	if most := r.usable - 35; size > most {
		least := (r.usable-12)*32/255 - 23
		local = least + (size-least)%(r.usable-4)
		if local > most {
			local = least
		}
	}
	end := local
	if local < size {
		end += 4 // number of the first overflow page
	}
	if end > len(cell) {
		return nil, 0, xerrors.New("row past the end of its page")
	}
	if local == size {
		return cell[:size], end, nil
	}

	data := append([]byte(nil), cell[:local]...)
	next := binary.BigEndian.Uint32(cell[local:])
	for len(data) < size {
		page, err := r.page(next)
		if err != nil {
			return nil, 0, err
		}
		next = binary.BigEndian.Uint32(page)
		data = append(data, page[4:min(len(page), 4+size-len(data))]...)
	}
	return data, end, nil
}

// columnSize returns the size of a column of the serial type typ.
func columnSize(typ uint64) uint64 {
	switch {
	case typ < 5: // NULL, integers of 1 to 4 bytes
		return typ
	case typ == 5:
		return 6
	case typ < 8:
		return 8
	case typ < 12: // the constants 0 and 1, reserved types
		return 0
	}
	return (typ - 12) / 2 // blob, or text when odd
}

// varint decodes the integer at the start of b, and returns the bytes after it.
func varint(b []byte) (uint64, []byte) {
	var v uint64
	for i, c := range b {
		if i == 8 {
			return v<<8 | uint64(c), b[9:]
		}
		v = v<<7 | uint64(c&0x7f)
		if c < 0x80 {
			return v, b[i+1:]
		}
	}
	return v, nil
}
