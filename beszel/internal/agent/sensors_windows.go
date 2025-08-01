//go:build windows

//go:generate dotnet build -c Release lhm/beszel_lhm.csproj

package agent

import (
	"bufio"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/sensors"
)

type lhmProcess struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	scanner *bufio.Scanner

	// Process management
	mu               sync.Mutex
	isRunning        bool
	stoppedNoSensors bool // true if process was stopped due to no sensors

	// Sensor tracking
	consecutiveNoSensors int

	// Paths for cleanup
	execPath string
	tempDir  string
}

//go:embed all:lhm/bin/Release/net48
var lhmFs embed.FS

var (
	beszelLhm   *lhmProcess
	processOnce sync.Once
)

var errNoSensors = errors.New("no sensors found (try running as admin)")

func newlhmProcess() (*lhmProcess, error) {
	destDir := filepath.Join(os.TempDir(), "beszel")
	execPath := filepath.Join(destDir, "beszel_lhm.exe")

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}

	// Only copy if executable doesn't exist
	if _, err := os.Stat(execPath); os.IsNotExist(err) {
		if err := copyEmbeddedDir(lhmFs, "lhm/bin/Release/net48", destDir); err != nil {
			return nil, fmt.Errorf("failed to copy embedded directory: %w", err)
		}
	}

	lhm := &lhmProcess{
		execPath: execPath,
		tempDir:  destDir,
	}

	// Start the process immediately
	if err := lhm.startProcess(); err != nil {
		return nil, fmt.Errorf("failed to start process: %w", err)
	}

	return lhm, nil
}

// startProcess initializes and starts the external process
func (lhm *lhmProcess) startProcess() error {
	// Clean up any existing process (but preserve files)
	lhm.cleanupProcess()

	cmd := exec.Command(lhm.execPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return err
	}

	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return err
	}

	lhm.mu.Lock()
	lhm.cmd = cmd
	lhm.stdin = stdin
	lhm.stdout = stdout
	lhm.scanner = bufio.NewScanner(stdout)
	lhm.isRunning = true
	lhm.mu.Unlock()

	// Give process a moment to initialize
	time.Sleep(100 * time.Millisecond)

	return nil
}

// cleanupProcess terminates the process and closes resources but preserves files
func (lhm *lhmProcess) cleanupProcess() {
	lhm.mu.Lock()
	defer lhm.mu.Unlock()

	// Kill the process and wait for it to exit
	if lhm.cmd != nil && lhm.cmd.Process != nil {
		lhm.cmd.Process.Kill()
		lhm.cmd.Wait()
	}

	// Close the stdin / stdout pipes
	if lhm.stdin != nil {
		lhm.stdin.Close()
		lhm.stdin = nil
	}
	if lhm.stdout != nil {
		lhm.stdout.Close()
		lhm.stdout = nil
	}

	// Reset the process state
	lhm.cmd = nil
	lhm.scanner = nil
	lhm.isRunning = false
	lhm.stoppedNoSensors = false

	// Reset sensor tracking when process is cleaned up
	lhm.consecutiveNoSensors = 0
}

func (lhm *lhmProcess) getTemps() (temps []sensors.TemperatureStat, err error) {
	lhm.mu.Lock()

	// If process was stopped due to no sensors, don't restart
	if lhm.stoppedNoSensors {
		lhm.mu.Unlock()
		return temps, errNoSensors
	}

	// If process is not running, try to restart it once
	if !lhm.isRunning || lhm.stdin == nil || lhm.scanner == nil {
		lhm.mu.Unlock() // Unlock before calling startProcess (which locks)
		err := lhm.startProcess()
		if err != nil {
			return temps, err
		}
		lhm.mu.Lock() // Re-lock for the rest of the function
	}

	_, err = fmt.Fprintln(lhm.stdin, "getTemps")
	if err != nil {
		lhm.isRunning = false
		lhm.mu.Unlock()
		return temps, fmt.Errorf("failed to send command: %w", err)
	}

	// Read all sensor lines until we hit an empty line or EOF
	for lhm.scanner.Scan() {
		line := strings.TrimSpace(lhm.scanner.Text())
		if line == "" {
			// Empty line indicates end of sensor data
			break
		}

		parts := strings.Split(line, "|")
		if len(parts) != 2 {
			slog.Debug("Invalid sensor format", "line", line)
			continue
		}

		name := strings.TrimSpace(parts[0])
		valueStr := strings.TrimSpace(parts[1])

		value, err := strconv.ParseFloat(valueStr, 64)
		if err != nil {
			slog.Debug("Failed to parse temperature", "err", err, "line", line)
			continue
		}

		if name == "" || value <= 0 || value > 150 {
			slog.Debug("Invalid sensor", "name", name, "val", value, "line", line)
			continue
		}

		temps = append(temps, sensors.TemperatureStat{
			SensorKey:   name,
			Temperature: value,
		})
	}

	if err := lhm.scanner.Err(); err != nil {
		lhm.isRunning = false
		lhm.mu.Unlock()
		return temps, err
	}

	// If no sensors are found, stop the process after a few consecutive attempts
	if len(temps) == 0 {
		lhm.consecutiveNoSensors++
		if lhm.consecutiveNoSensors >= 3 {
			lhm.stoppedNoSensors = true
			slog.Warn(errNoSensors.Error())
			lhm.mu.Unlock()
			lhm.cleanup()
			return temps, errNoSensors
		}
	} else {
		lhm.consecutiveNoSensors = 0
	}

	lhm.mu.Unlock()
	return temps, nil
}

// getSensorTemps attempts to pull sensor temperatures from the embedded LHM process.
// NB: LibreHardwareMonitorLib requires admin privileges to access all available sensors.
func getSensorTemps(ctx context.Context) (temps []sensors.TemperatureStat, err error) {
	defer func() {
		if err != nil {
			slog.Debug("Error reading sensors", "err", err)
		}
	}()

	// Initialize process once
	processOnce.Do(func() {
		beszelLhm, err = newlhmProcess()
	})

	if err != nil {
		return temps, fmt.Errorf("failed to initialize lhm: %w", err)
	}

	if beszelLhm == nil {
		return temps, fmt.Errorf("lhm not available")
	}

	return beszelLhm.getTemps()
}

// CleanupLhm stops the background lhm process
// func CleanupLhm() {
// 	if beszelLhm != nil {
// 		beszelLhm.Stop()
// 	}
// }

// Stop gracefully stops the background process and cleans up resources
// func (lhm *lhmProcess) Stop() {
// 	lhm.cleanup()
// }

// cleanup terminates the process and closes resources
func (lhm *lhmProcess) cleanup() {
	// First clean up the process
	lhm.cleanupProcess()

	// Then clean up temp directory
	lhm.mu.Lock()
	defer lhm.mu.Unlock()
	if lhm.tempDir != "" {
		os.RemoveAll(lhm.tempDir)
		lhm.tempDir = ""
	}
	slog.Info("LHM process cleaned up")
}

// copyEmbeddedDir copies the embedded directory to the destination path
func copyEmbeddedDir(fs embed.FS, srcPath, destPath string) error {
	entries, err := fs.ReadDir(srcPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(destPath, 0755); err != nil {
		return err
	}

	for _, entry := range entries {
		srcEntryPath := path.Join(srcPath, entry.Name())
		destEntryPath := filepath.Join(destPath, entry.Name())

		if entry.IsDir() {
			if err := copyEmbeddedDir(fs, srcEntryPath, destEntryPath); err != nil {
				return err
			}
			continue
		}

		data, err := fs.ReadFile(srcEntryPath)
		if err != nil {
			return err
		}

		if err := os.WriteFile(destEntryPath, data, 0755); err != nil {
			return err
		}
	}

	return nil
}
