package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

const maxStudents = 20_000

// Column names in English and German.
var columns = map[string]string{
	"name": "name", "username": "username", "class": "class", "limit": "limit",
	"benutzername": "username", "klasse": "class", "speicher": "limit",
}

// readStudentList reads a CSV file as Excel saves it. German Excel uses semicolons and an older text encoding.
func readStudentList(content []byte) ([]NewStudent, error) {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(content) {
		content, _ = charmap.Windows1252.NewDecoder().Bytes(content)
	}
	first, _, _ := bytes.Cut(content, []byte("\n"))
	reader := csv.NewReader(bytes.NewReader(content))
	if bytes.Count(first, []byte(";")) > bytes.Count(first, []byte(",")) {
		reader.Comma = ';'
	}
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true

	header, err := reader.Read()
	if err != nil {
		return nil, bad("csv", "", "the file is empty or not a CSV file")
	}
	at := map[string]int{}
	for i, title := range header {
		if name, ok := columns[strings.ToLower(strings.TrimSpace(title))]; ok {
			at[name] = i
		}
	}
	_, hasName := at["name"]
	_, hasUsername := at["username"]
	if !hasName || !hasUsername {
		return nil, bad("columns", "", `the first line must name the columns, with at least "name" and "username"`)
	}
	list := []NewStudent{}
	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, bad("csv", "", err.Error())
		}
		field := func(name string) string {
			if i, ok := at[name]; ok && i < len(row) {
				return strings.TrimSpace(row[i])
			}
			return ""
		}
		if strings.TrimSpace(strings.Join(row, "")) == "" {
			continue
		}
		n := NewStudent{Username: field("username"), Name: field("name"), Class: field("class")}
		if text := field("limit"); text != "" {
			if n.LimitBytes, err = parseSize(text); err != nil {
				return nil, bad("limit", n.Username, err.Error())
			}
		}
		if len(list) == maxStudents {
			return nil, bad("csv", "", fmt.Sprintf("the file has more than %d students", maxStudents))
		}
		list = append(list, n)
	}
	if len(list) == 0 {
		return nil, bad("csv", "", "the file has no students")
	}
	return list, nil
}

// parseSize reads "2GB", "500 MB" or "1,5 GB". A plain number means GB.
func parseSize(text string) (int64, error) {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(text), " ", ""))
	unit := float64(1 << 30)
	if rest, ok := strings.CutSuffix(clean, "MB"); ok {
		clean, unit = rest, 1<<20
	} else {
		clean = strings.TrimSuffix(clean, "GB")
	}
	n, err := strconv.ParseFloat(strings.Replace(clean, ",", ".", 1), 64)
	if size := n * unit; err != nil || math.IsNaN(n) || size < 1<<20 || size > 1<<50 {
		return 0, fmt.Errorf("%q is not a storage limit. Use something like 500MB or 2GB", text)
	}
	return int64(n * unit), nil
}
