// Package textutil normalises file names so that every database matches them identically.
package textutil

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Fold returns the NFC, case-folded form used for matching and name ordering.
func Fold(s string) string {
	if isASCII(s) {
		return strings.ToLower(s)
	}
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(s)))
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// Clean makes a raw file name safe to store. Names that are not valid UTF-8 (or
// contain NUL) get the bad bytes replaced and a short hash so they stay unique.
func Clean(name string) string {
	if utf8.ValidString(name) && !strings.ContainsRune(name, 0) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	s := strings.ReplaceAll(strings.ToValidUTF8(name, "\uFFFD"), "\x00", "\uFFFD")
	return s + "~" + hex.EncodeToString(sum[:4])
}

// Ext returns the folded extension without the dot. Dot files have none.
func Ext(name string) string {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 || len(name)-i > 17 {
		return ""
	}
	return Fold(name[i+1:])
}

var categories = map[string]string{
	"document":     "pdf doc docx odt rtf txt md",
	"spreadsheet":  "xls xlsx xlsm ods csv tsv",
	"presentation": "ppt pptx odp",
	"image":        "jpg jpeg png gif bmp tif tiff webp svg heic raw",
	"video":        "mp4 mkv avi mov wmv webm m4v mpg mpeg",
	"audio":        "mp3 wav flac aac ogg m4a wma",
	"archive":      "zip rar 7z tar gz tgz bz2 xz zst iso",
	"code":         "go py js ts java c h cpp cs rs rb php sh ps1 sql json yaml yml xml toml",
	"email":        "eml msg pst ost mbox",
	"log":          "log",
}

// CategoryExts returns the extensions of a file type category.
func CategoryExts(name string) ([]string, bool) {
	v, ok := categories[name]
	return strings.Fields(v), ok
}

// Categories lists the known category names.
func Categories() []string {
	out := make([]string, 0, len(categories))
	for k := range categories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
