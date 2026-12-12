package search

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

const ftsCandidates = `SELECT i.path,i.device,i.inode,i.folded_name FROM names
CROSS JOIN items i ON i.id = names.rowid WHERE i.source = ? AND names MATCH ?`

const shortCandidates = `SELECT i.path,i.device,i.inode,i.folded_name FROM items i
WHERE i.source = ? AND instr(i.folded_name, ?) > 0`

const directoryRange = " AND i.path >= ? AND i.path < ?"

// Visit streams small batches of filename matches under a canonical source
// directory. The visitor must consume each batch before returning. Returning
// false stops iteration after the caller's authorized limit.
func (idx *Index) Visit(ctx context.Context, name, directory, terms string, visit func([]Entry) bool) error {
	ctx, done, err := idx.begin(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := idx.wait(ctx, name); err != nil {
		return err
	}
	words := strings.Fields(strings.ToLower(terms))
	if len(words) == 0 {
		return nil
	}
	ftsTerms := make([]string, 0, min(len(words), 16))
	for _, word := range words {
		if len(ftsTerms) == 16 {
			break
		}
		if utf8.RuneCountInString(word) >= 3 {
			// Each searchable word is a literal substring, including any
			// punctuation. The query syntax itself is always generated here.
			ftsTerms = append(ftsTerms, `"`+strings.ReplaceAll(word, `"`, `""`)+`"`)
		}
	}
	query, text := shortCandidates, words[0]
	if len(ftsTerms) != 0 {
		// CROSS JOIN prevents SQLite from walking each path in the scope
		// and starting a new MATCH at every row. MATCH drives rowid lookups.
		query, text = ftsCandidates, strings.Join(ftsTerms, " AND ")
	}
	args := []any{name, text}
	if directory != "/" {
		query += directoryRange
		args = append(args, directory+"/", directory+"0")
	}
	rows, err := idx.reader.QueryContext(ctx, query+" ORDER BY i.path", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var batch [64]Entry
	count := 0
	for rows.Next() {
		var entry Entry
		var device, inode int64
		var folded string
		if err := rows.Scan(&entry.Path, &device, &inode, &folded); err != nil {
			return err
		}
		entry.Device, entry.Inode = uint64(device), uint64(inode)
		if !orderedMatch(folded, words) {
			continue
		}
		batch[count] = entry
		count++
		if count == len(batch) {
			if !visit(batch[:count]) {
				return rows.Err()
			}
			count = 0
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != 0 {
		visit(batch[:count])
	}
	return nil
}

func orderedMatch(filename string, words []string) bool {
	for _, word := range words {
		offset := strings.Index(filename, word)
		if offset < 0 {
			return false
		}
		filename = filename[offset+len(word):]
	}
	return true
}

// InodeCandidates returns index paths that need live validation by the caller.
// Device 0 accepts all devices within the configured source.
func (idx *Index) InodeCandidates(ctx context.Context, name string, device, inode uint64) ([]string, error) {
	ctx, done, err := idx.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if err := idx.wait(ctx, name); err != nil {
		return nil, err
	}
	query := "SELECT path FROM items WHERE source = ? AND inode = ?"
	args := []any{name, int64(inode)}
	if device != 0 {
		query += " AND device = ?"
		args = append(args, int64(device))
	}
	const maxLinks = 4096
	rows, err := idx.reader.QueryContext(ctx, query+" ORDER BY path LIMIT ?", append(args, maxLinks+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		if len(paths) == maxLinks {
			return nil, errors.New("too many indexed links for inode")
		}
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}
