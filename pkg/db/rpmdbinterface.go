package dbi

type Entry struct {
	Value []byte
	Err   error
}

// MaxHeader is the limit of rpm on the size of a header, in bytes.
const MaxHeader = 256 << 20

type RpmDBInterface interface {
	// Read returns the headers of MaxHeader bytes at most, up to an error.
	// The caller must receive until the channel closes.
	Read() <-chan Entry
	// Walk calls f with each header, up to an error of the database or of f, which
	// it returns. A header of more than limit bytes is an error. f may keep a header.
	Walk(limit int, f func(header []byte) error) error
	Close() error
}

// Read implements the method Read of db with its method Walk.
func Read(db RpmDBInterface) <-chan Entry {
	entries := make(chan Entry)
	go func() {
		defer close(entries)
		err := db.Walk(MaxHeader, func(header []byte) error {
			entries <- Entry{Value: header}
			return nil
		})
		if err != nil {
			entries <- Entry{Err: err}
		}
	}()
	return entries
}
