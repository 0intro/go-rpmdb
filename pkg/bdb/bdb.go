package bdb

import (
	"io"
	"os"

	dbi "github.com/knqyf263/go-rpmdb/pkg/db"
	"golang.org/x/xerrors"
)

var validPageSizes = map[uint32]struct{}{
	512:   {},
	1024:  {},
	2048:  {},
	4096:  {},
	8192:  {},
	16384: {},
	32768: {},
	65536: {},
}

type BerkeleyDB struct {
	file         *os.File
	HashMetadata *HashMetadataPage
}

func Open(path string) (_ *BerkeleyDB, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			file.Close()
		}
	}()

	// read just a bit in to parse at least the metadata...
	metadataBuff := make([]byte, 512)
	_, err = file.Read(metadataBuff)
	if err != nil {
		return nil, xerrors.Errorf("failed to read metadata: %w", err)
	}

	_, err = file.Seek(0, io.SeekStart)
	if err != nil {
		return nil, xerrors.Errorf("failed to seek db file: %w", err)
	}

	hashMetadata, err := ParseHashMetadataPage(metadataBuff)
	if err != nil {
		return nil, err
	}

	if _, ok := validPageSizes[hashMetadata.PageSize]; !ok {
		return nil, xerrors.Errorf("unexpected page size: %+v", hashMetadata.PageSize)
	}

	return &BerkeleyDB{
		file:         file,
		HashMetadata: hashMetadata,
	}, nil
}

func (db *BerkeleyDB) Close() error {
	return db.file.Close()
}

func (db *BerkeleyDB) Read() <-chan dbi.Entry {
	return dbi.Read(db)
}

func (db *BerkeleyDB) Walk(limit int, f func(header []byte) error) error {
	// A page holds the data of a single value, so the values fit in the file.
	used := make(map[uint32]bool)

	for pageNum := uint32(0); pageNum <= db.HashMetadata.LastPageNo; pageNum++ {
		pageData, err := readPage(db.file, pageNum, db.HashMetadata.PageSize)
		if err != nil {
			return err
		}

		hashPageHeader, err := ParseHashPage(pageData, db.HashMetadata.Swapped)
		if err != nil {
			return err
		}

		if hashPageHeader.PageType != HashUnsortedPageType && // for RHEL/CentOS 5
			hashPageHeader.PageType != HashPageType {
			// skip over pages that do not have hash values
			continue
		}

		hashPageIndexes, err := HashPageValueIndexes(pageData, hashPageHeader.NumEntries, db.HashMetadata.Swapped)
		if err != nil {
			return err
		}

		for _, hashPageIndex := range hashPageIndexes {
			// the first byte is the page type, so we can peek at it first before parsing further...
			valuePageType := pageData[hashPageIndex]

			// Only Overflow pages contain package data, skip anything else.
			if valuePageType != HashOffIndexPageType {
				continue
			}

			// Traverse the page to concatenate the data that may span multiple pages.
			valueContent, err := hashPageValueContent(
				db.file,
				pageData,
				hashPageIndex,
				db.HashMetadata.PageSize,
				db.HashMetadata.Swapped,
				used,
				limit,
			)
			if err != nil {
				return err
			}
			if err := f(valueContent); err != nil {
				return err
			}
		}
	}
	return nil
}
