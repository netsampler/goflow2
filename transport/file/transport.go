// Package file implements a file/stdout transport.
package file

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/netsampler/goflow2/v3/transport"
)

// FileDriver writes formatted messages to stdout or a file.
type FileDriver struct {
	fileDestination string
	lineSeparator   string
	w               io.Writer
	file            *os.File
	lock            *sync.Mutex
	reloadCh        chan os.Signal
}

// Prepare registers flags for file transport configuration.
func (d *FileDriver) Prepare() error {
	flag.StringVar(&d.fileDestination, "transport.file", "", "File/console output (empty for stdout)")
	flag.StringVar(&d.lineSeparator, "transport.file.sep", "\n", "Line separator")
	// idea: add terminal coloring based on key partitioning (if any)
	return nil
}

func (d *FileDriver) openFile() error {
	file, err := os.OpenFile(d.fileDestination, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open file %s: %w", d.fileDestination, err)
	}
	d.file = file
	d.w = d.file
	return nil
}

// reopen opens a new file at the configured path, then closes the previous
// one. When the open fails, the previous file stays in use.
func (d *FileDriver) reopen(reloadCh <-chan os.Signal) error {
	d.lock.Lock()
	defer d.lock.Unlock()
	// A stopped watcher may still have a queued signal.
	if d.reloadCh != reloadCh {
		return nil
	}
	old := d.file
	if err := d.openFile(); err != nil {
		return err
	}
	if err := old.Close(); err != nil {
		return fmt.Errorf("close previous file: %w", err)
	}
	return nil
}

// Init initializes the output destination and reload handling.
func (d *FileDriver) Init() error {
	d.lock.Lock()
	defer d.lock.Unlock()
	if d.fileDestination == "" {
		d.w = os.Stdout
		return nil
	}
	if err := d.openFile(); err != nil {
		return fmt.Errorf("file transport init: %w", err)
	}

	reloadCh := make(chan os.Signal, 1)
	d.reloadCh = reloadCh
	signal.Notify(reloadCh, syscall.SIGHUP)
	go func() {
		for range reloadCh {
			if err := d.reopen(reloadCh); err != nil {
				slog.Error("error reopening file", slog.String("error", err.Error()))
			}
		}
	}()
	return nil
}

// Send writes a formatted message and separator to the destination. The lock
// covers both writes, so a message is never split by a concurrent Send or by a
// reopen on SIGHUP.
func (d *FileDriver) Send(key, data []byte) error {
	d.lock.Lock()
	defer d.lock.Unlock()
	w := d.w
	if len(data) > 0 {
		if _, err := w.Write(data); err != nil {
			return fmt.Errorf("write message: %w", err)
		}
	}
	if d.lineSeparator == "" {
		return nil
	}
	_, err := w.Write([]byte(d.lineSeparator))
	if err != nil {
		return fmt.Errorf("write separator: %w", err)
	}
	return nil
}

// Close closes the output file and stops reload handling.
func (d *FileDriver) Close() error {
	d.lock.Lock()
	defer d.lock.Unlock()
	if reloadCh := d.reloadCh; reloadCh != nil {
		d.reloadCh = nil
		signal.Stop(reloadCh)
		close(reloadCh)
		if err := d.file.Close(); err != nil {
			return fmt.Errorf("close output file: %w", err)
		}
	}
	return nil
}

func init() {
	d := &FileDriver{
		lock: &sync.Mutex{},
	}
	transport.RegisterTransportDriver("file", d)
}
