package encode

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ExtractTar safely extracts a tar stream into destDir, applying the same
// caps as ExtractZip. A gzipped stream is detected and decompressed, so this
// accepts both .tar and .tar.gz/.tgz. compressedSize is the size of the
// on-the-wire bytes and is only used for the compression ratio check; pass 0
// when it is unknown.
func ExtractTar(reader io.Reader, compressedSize int64, destDir string) error {
	if compressedSize > maxZipCompressedBytes {
		return fmt.Errorf("archive exceeds maximum compressed size")
	}

	buffered, gzipped, err := peekGzip(reader)
	if err != nil {
		return err
	}
	if gzipped {
		decompressed, err := gzip.NewReader(buffered)
		if err != nil {
			return fmt.Errorf("invalid gzip stream: %w", err)
		}
		defer decompressed.Close()
		buffered = decompressed
	}

	archive := tar.NewReader(buffered)
	var fileCount int
	var totalUncompressed int64

	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid tar archive: %w", err)
		}

		switch header.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader:
			// Directories are created as their files are written, and the
			// pax global header git archive emits carries no content. Both
			// are skipped before path validation so that the "./" entry GNU
			// tar writes for the archive root does not look like traversal.
			continue
		case tar.TypeReg:
		default:
			// Symlinks, hardlinks, devices and fifos have no place in a static
			// site and are the classic tar escape hatch out of destDir.
			return fmt.Errorf("tar entry has an unsupported type: %s", header.Name)
		}

		name, err := safeEntryPath(header.Name, destDir)
		if err != nil {
			return err
		}
		if isBlockedExtension(name) {
			return fmt.Errorf("tar entry has a disallowed file type: %s", header.Name)
		}

		fileCount++
		if fileCount > maxZipFiles {
			return fmt.Errorf("archive contains too many files")
		}
		if header.Size > maxSingleFileBytes {
			return fmt.Errorf("tar entry exceeds maximum file size: %s", header.Name)
		}
		totalUncompressed += header.Size
		if totalUncompressed > maxZipUncompressedBytes {
			return fmt.Errorf("archive exceeds maximum uncompressed size")
		}
		if err := checkCompressionRatio(compressedSize, totalUncompressed); err != nil {
			return err
		}

		if err := writeTarEntry(archive, filepath.Join(destDir, filepath.FromSlash(name))); err != nil {
			return err
		}
	}

	if fileCount == 0 {
		return fmt.Errorf("archive contains no files")
	}
	return nil
}

func writeTarEntry(archive *tar.Reader, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return err
	}

	out, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer out.Close()

	written, err := io.Copy(out, io.LimitReader(archive, maxSingleFileBytes+1))
	if err != nil {
		return err
	}
	if written > maxSingleFileBytes {
		return fmt.Errorf("tar entry exceeds maximum file size while extracting: %s", destPath)
	}
	return nil
}

// safeEntryPath normalizes an archive entry name and rejects anything that
// would write outside destDir or nest absurdly deep.
func safeEntryPath(entryName string, destDir string) (string, error) {
	name := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(entryName, "\\", "/")))
	if name == "." || name == ".." || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || strings.Contains(name, "/../") {
		return "", fmt.Errorf("archive entry has an invalid path: %s", entryName)
	}
	if strings.Count(name, "/") > maxPathDepth {
		return "", fmt.Errorf("archive entry path is too deep: %s", entryName)
	}

	cleanDest := filepath.Clean(filepath.Join(destDir, filepath.FromSlash(name)))
	cleanRoot := filepath.Clean(destDir)
	if cleanDest == cleanRoot || !strings.HasPrefix(cleanDest, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry escapes destination directory: %s", entryName)
	}
	return name, nil
}

// peekGzip reports whether the stream starts with the gzip magic bytes,
// returning a reader that still yields them.
func peekGzip(reader io.Reader) (io.Reader, bool, error) {
	magic := make([]byte, 2)
	read, err := io.ReadFull(reader, magic)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return strings.NewReader(string(magic[:read])), false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return io.MultiReader(strings.NewReader(string(magic)), reader), magic[0] == 0x1f && magic[1] == 0x8b, nil
}
