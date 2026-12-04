package encode

import (
	"bytes"
	"fmt"
)

// ArchiveKind is the container format of an uploaded bundle.
type ArchiveKind string

const (
	ArchiveZip     ArchiveKind = "zip"
	ArchiveTar     ArchiveKind = "tar"
	ArchiveUnknown ArchiveKind = ""
)

// DetectArchive sniffs the container format from the leading bytes rather than
// trusting a filename or a Content-Type, both of which agents get wrong.
func DetectArchive(data []byte) ArchiveKind {
	switch {
	case bytes.HasPrefix(data, []byte("PK\x03\x04")), bytes.HasPrefix(data, []byte("PK\x05\x06")), bytes.HasPrefix(data, []byte("PK\x07\x08")):
		return ArchiveZip
	case bytes.HasPrefix(data, []byte{0x1f, 0x8b}):
		return ArchiveTar // a gzip stream, which ExtractTar decompresses
	case len(data) >= 262 && bytes.HasPrefix(data[257:262], []byte("ustar")):
		return ArchiveTar
	default:
		return ArchiveUnknown
	}
}

// ExtractArchive extracts a zip or tar/tar.gz bundle into destDir, picking the
// extractor from the sniffed format. Both paths enforce the same size, count,
// ratio, depth and file type caps.
func ExtractArchive(data []byte, destDir string) error {
	if int64(len(data)) > maxZipCompressedBytes {
		return fmt.Errorf("archive exceeds maximum compressed size")
	}

	switch DetectArchive(data) {
	case ArchiveZip:
		return ExtractZip(bytes.NewReader(data), int64(len(data)), destDir)
	case ArchiveTar:
		return ExtractTar(bytes.NewReader(data), int64(len(data)), destDir)
	default:
		return fmt.Errorf("unrecognized archive: expected a zip, tar or tar.gz bundle")
	}
}
