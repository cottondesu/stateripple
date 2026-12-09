package adapters

import (
	"errors"
	"io"
	"os"
)

type goProcessOutput struct {
	reader, writer *os.File
	target         io.Writer
}

func newGoProcessOutput(target io.Writer) (*goProcessOutput, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	if target == nil {
		target = io.Discard
	}
	return &goProcessOutput{reader, writer, target}, nil
}

func (p *goProcessOutput) copy() error {
	_, err := io.Copy(p.target, p.reader)
	return err
}

func (p *goProcessOutput) close() error {
	return errors.Join(closeGoPipe(p.reader), closeGoPipe(p.writer))
}

func closeGoPipe(f *os.File) error {
	err := f.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}
