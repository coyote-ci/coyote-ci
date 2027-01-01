package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"slices"
)

const artifactDirectoryChunk = 256

func visitSortedArtifactDirectory(ctx context.Context, root *os.Root, dir string, visit func(string) error) (err error) {
	directory, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	var scratch string
	defer func() {
		if scratch != "" {
			err = errors.Join(err, os.RemoveAll(scratch))
		}
	}()
	// Each level holds at most one run; merging equal-sized runs bounds both open files and retained run names.
	var runs [64]string
	for {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		names, readErr := directory.Readdirnames(artifactDirectoryChunk)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		slices.Sort(names)
		if scratch == "" && len(names) < artifactDirectoryChunk {
			for _, name := range names {
				if visitErr := visit(name); visitErr != nil {
					return visitErr
				}
			}
			return nil
		}
		if len(names) == 0 {
			break
		}
		if scratch == "" {
			scratch, err = os.MkdirTemp("", "coyote-artifact-sort-")
			if err != nil {
				return err
			}
		}
		run, writeErr := writeArtifactNameRun(scratch, func(writer *bufio.Writer) error {
			for _, name := range names {
				if _, nameErr := writer.WriteString(name + "\x00"); nameErr != nil {
					return nameErr
				}
			}
			return nil
		})
		if writeErr != nil {
			return writeErr
		}
		for level := range runs {
			if runs[level] == "" {
				runs[level] = run
				break
			}
			run, err = mergeArtifactNameRuns(ctx, scratch, runs[level], run)
			if err != nil {
				return err
			}
			runs[level] = ""
		}
	}
	var sorted string
	for _, run := range runs {
		if run == "" {
			continue
		}
		if sorted == "" {
			sorted = run
			continue
		}
		sorted, err = mergeArtifactNameRuns(ctx, scratch, sorted, run)
		if err != nil {
			return err
		}
	}
	return readArtifactNameRun(sorted, func(reader *bufio.Reader) error {
		for {
			record, readErr := readArtifactName(reader)
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
			if visitErr := visit(record[:len(record)-1]); visitErr != nil {
				return visitErr
			}
		}
	})
}

func writeArtifactNameRun(dir string, write func(*bufio.Writer) error) (string, error) {
	file, err := os.CreateTemp(dir, "run-")
	if err != nil {
		return "", err
	}
	writer := bufio.NewWriter(file)
	return file.Name(), errors.Join(write(writer), writer.Flush(), file.Close())
}

func readArtifactNameRun(name string, read func(*bufio.Reader) error) error {
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(read(bufio.NewReader(file)), file.Close())
}

func readArtifactName(reader *bufio.Reader) (string, error) {
	record, err := reader.ReadString(0)
	if errors.Is(err, io.EOF) && record != "" {
		return "", io.ErrUnexpectedEOF
	}
	return record, err
}

func mergeArtifactNameRuns(ctx context.Context, dir, first, second string) (string, error) {
	merged, err := writeArtifactNameRun(dir, func(writer *bufio.Writer) error {
		return readArtifactNameRun(first, func(left *bufio.Reader) error {
			return readArtifactNameRun(second, func(right *bufio.Reader) error {
				return mergeArtifactNames(ctx, writer, left, right)
			})
		})
	})
	if err != nil {
		return "", err
	}
	return merged, errors.Join(os.Remove(first), os.Remove(second))
}

func mergeArtifactNames(ctx context.Context, writer *bufio.Writer, left, right *bufio.Reader) error {
	leftName, leftErr := readArtifactName(left)
	rightName, rightErr := readArtifactName(right)
	for {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		if leftErr != nil && !errors.Is(leftErr, io.EOF) {
			return leftErr
		}
		if rightErr != nil && !errors.Is(rightErr, io.EOF) {
			return rightErr
		}
		if leftErr != nil && rightErr != nil {
			return nil
		}
		if leftErr == nil && (rightErr != nil || leftName <= rightName) {
			if _, err := writer.WriteString(leftName); err != nil {
				return err
			}
			leftName, leftErr = readArtifactName(left)
		} else {
			if _, err := writer.WriteString(rightName); err != nil {
				return err
			}
			rightName, rightErr = readArtifactName(right)
		}
	}
}
