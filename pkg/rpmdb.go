package rpmdb

import (
	"bytes"
	"unsafe"

	"github.com/knqyf263/go-rpmdb/pkg/bdb"
	dbi "github.com/knqyf263/go-rpmdb/pkg/db"
	"github.com/knqyf263/go-rpmdb/pkg/ndb"
	"github.com/knqyf263/go-rpmdb/pkg/sqlite3"
	"golang.org/x/xerrors"
)

type RpmDB struct {
	db dbi.RpmDBInterface
}

func Open(path string) (*RpmDB, error) {
	// SQLite3 Open() returns nil, nil in case of DB format other than SQLite3
	sqldb, err := sqlite3.Open(path)
	if err != nil && !xerrors.Is(err, sqlite3.ErrorInvalidSQLite3) {
		return nil, err
	}
	if sqldb != nil {
		return &RpmDB{db: sqldb}, nil
	}

	// NDB Open() returns nil, nil in case of DB format other than NDB
	ndbh, err := ndb.Open(path)
	if err != nil && !xerrors.Is(err, ndb.ErrorInvalidNDB) {
		return nil, err
	}
	if ndbh != nil {
		return &RpmDB{db: ndbh}, nil
	}

	odb, err := bdb.Open(path)
	if err != nil {
		return nil, err
	}

	return &RpmDB{
		db: odb,
	}, nil

}

func (d *RpmDB) Close() error {
	return d.db.Close()
}

func (d *RpmDB) Package(name string) (*PackageInfo, error) {
	pkgs, err := d.ListPackages()
	if err != nil {
		return nil, xerrors.Errorf("unable to list packages: %w", err)
	}

	for _, pkg := range pkgs {
		if pkg.Name == name {
			return pkg, nil
		}
	}
	return nil, xerrors.Errorf("%s is not installed", name)
}

func (d *RpmDB) ListPackages() ([]*PackageInfo, error) {
	var pkgList []*PackageInfo
	var err error
	d.Packages(dbi.MaxHeader)(func(pkg *PackageInfo, e error) bool {
		if e != nil {
			pkgList, err = nil, e
			return false
		}
		pkgList = append(pkgList, pkg)
		return true
	})
	return pkgList, err
}

// errStop ends a walk whose caller has what it wants.
var errStop = xerrors.New("stop")

// Packages returns an iterator over the packages of the database, up to an error,
// which it gives with a nil package. A header of more than limit bytes is an error,
// and so are string arrays that take more than limit bytes of memory beside their text.
// Those of a real header take less than twice its size. ListPackages uses dbi.MaxHeader.
func (d *RpmDB) Packages(limit int) func(yield func(*PackageInfo, error) bool) {
	return func(yield func(*PackageInfo, error) bool) {
		err := d.db.Walk(limit, func(header []byte) error {
			pkg, err := newPackage(header, limit)
			if err == nil && !yield(pkg, nil) {
				err = errStop
			}
			return err
		})
		if err != nil && err != errStop {
			yield(nil, err)
		}
	}
}

func newPackage(header []byte, limit int) (*PackageInfo, error) {
	indexEntries, err := headerImport(header)
	if err != nil {
		return nil, xerrors.Errorf("error during importing header: %w", err)
	}

	left := limit / int(unsafe.Sizeof("")) // strings
	for _, ie := range indexEntries {
		if ie.Info.Type == RPM_STRING_ARRAY_TYPE {
			left -= bytes.Count(ie.Data, []byte{0})
		}
	}
	if left < 0 {
		return nil, xerrors.Errorf("the strings of a header take more than %d bytes beside their text", limit)
	}

	pkg, err := getNEVRA(indexEntries)
	if err != nil {
		return nil, xerrors.Errorf("invalid package info: %w", err)
	}
	return pkg, nil
}
