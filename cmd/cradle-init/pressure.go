package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const (
	psiTriggerSome = "some 20000 500000\x00"
	psiTriggerFull = "full 10000 500000\x00"

	pressurePollFast = 500 * time.Millisecond
	pressurePollIdle = 2 * time.Second
)

type pressureConfig struct {
	psiPath     string
	meminfoPath string
	pollFast    time.Duration
	pollIdle    time.Duration
	psiEvents   int16
	openPSI     func(path, trigger string) (int, error)
	drainPSI    func(fd int)
}

func defaultPressureConfig(proc string) pressureConfig {
	return pressureConfig{
		psiPath:     proc + "/pressure/memory",
		meminfoPath: proc + "/meminfo",
		pollFast:    pressurePollFast,
		pollIdle:    pressurePollIdle,
		psiEvents:   unix.POLLPRI,
		openPSI:     openPSITrigger,
	}
}

func openPSITrigger(path, trigger string) (int, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if _, err := unix.Write(fd, []byte(trigger)); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func handlePressure(cfg pressureConfig) http.HandlerFunc {
	if cfg.pollFast <= 0 {
		cfg.pollFast = pressurePollFast
	}
	if cfg.pollIdle <= 0 {
		cfg.pollIdle = pressurePollIdle
	}
	if cfg.psiEvents == 0 {
		cfg.psiEvents = unix.POLLPRI
	}
	if cfg.openPSI == nil {
		cfg.openPSI = openPSITrigger
	}
	return func(w http.ResponseWriter, r *http.Request) {
		servePressure(w, r, cfg)
	}
}

func servePressure(w http.ResponseWriter, r *http.Request, cfg pressureConfig) {
	var headroom uint64
	if raw := r.URL.Query().Get("headroom"); raw != "" {
		var err error
		headroom, err = strconv.ParseUint(raw, 10, 64)
		if err != nil {
			http.Error(w, "invalid headroom", http.StatusBadRequest)
			return
		}
	}

	var cancelPipe [2]int
	if err := unix.Pipe2(cancelPipe[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	stopCancel := context.AfterFunc(r.Context(), func() {
		_ = unix.Close(cancelPipe[1])
	})
	defer func() {
		if stopCancel() {
			_ = unix.Close(cancelPipe[1])
		}
		_ = unix.Close(cancelPipe[0])
	}()

	someFd, fullFd := -1, -1
	if fd, err := cfg.openPSI(cfg.psiPath, psiTriggerSome); err == nil {
		someFd = fd
	}
	if fd, err := cfg.openPSI(cfg.psiPath, psiTriggerFull); err == nil {
		fullFd = fd
	}
	defer func() {
		if someFd >= 0 {
			_ = unix.Close(someFd)
		}
		if fullFd >= 0 {
			_ = unix.Close(fullFd)
		}
	}()

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return
	}

	memBuf := make([]byte, 8192)
	lineBuf := make([]byte, 0, 96)

	balloonActive := false
	if headroom > 0 {
		if _, balloon, hasBalloon, err := readMemAvailBalloon(cfg.meminfoPath, memBuf); err == nil {
			balloonActive = !hasBalloon || balloon > 0
		}
	}

	fds := make([]unix.PollFd, 0, 3)
	for {
		fds = fds[:0]
		fds = append(fds, unix.PollFd{Fd: int32(cancelPipe[0]), Events: unix.POLLIN})
		someIdx, fullIdx := -1, -1
		if someFd >= 0 {
			someIdx = len(fds)
			fds = append(fds, unix.PollFd{Fd: int32(someFd), Events: cfg.psiEvents})
		}
		if fullFd >= 0 {
			fullIdx = len(fds)
			fds = append(fds, unix.PollFd{Fd: int32(fullFd), Events: cfg.psiEvents})
		}

		timeoutMs := -1
		if headroom > 0 {
			if balloonActive {
				timeoutMs = max(int(cfg.pollFast.Milliseconds()), 1)
			} else {
				timeoutMs = max(int(cfg.pollIdle.Milliseconds()), 1)
			}
		}

		n, err := unix.Poll(fds, timeoutMs)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				if r.Context().Err() != nil {
					return
				}
				continue
			}
			return
		}
		if n > 0 && fds[0].Revents != 0 {
			return
		}

		var level string
		if fullIdx >= 0 {
			rev := fds[fullIdx].Revents
			if rev&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				_ = unix.Close(fullFd)
				fullFd = -1
			} else if rev&cfg.psiEvents != 0 {
				level = "full"
				if cfg.drainPSI != nil {
					cfg.drainPSI(fullFd)
				}
			}
		}
		if someIdx >= 0 {
			rev := fds[someIdx].Revents
			if rev&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				_ = unix.Close(someFd)
				someFd = -1
			} else if rev&cfg.psiEvents != 0 {
				if level == "" {
					level = "some"
				}
				if cfg.drainPSI != nil {
					cfg.drainPSI(someFd)
				}
			}
		}

		if level != "" {
			avail, balloon, hasBalloon, err := readMemAvailBalloon(cfg.meminfoPath, memBuf)
			if err == nil {
				balloonActive = !hasBalloon || balloon > 0
			}
			if !writePressureEvent(w, rc, &lineBuf, level, avail) {
				return
			}
			continue
		}

		if n == 0 && headroom > 0 {
			avail, balloon, hasBalloon, err := readMemAvailBalloon(cfg.meminfoPath, memBuf)
			if err != nil {
				continue
			}
			balloonActive = !hasBalloon || balloon > 0
			if (!hasBalloon || balloon > 0) && avail < headroom {
				if !writePressureEvent(w, rc, &lineBuf, "low", avail) {
					return
				}
			}
		}
	}
}

func writePressureEvent(w http.ResponseWriter, rc *http.ResponseController, buf *[]byte, level string, memAvail uint64) bool {
	b := (*buf)[:0]
	b = append(b, `{"level":"`...)
	b = append(b, level...)
	b = append(b, `","mem_available":`...)
	b = strconv.AppendUint(b, memAvail, 10)
	b = append(b, "}\n"...)
	*buf = b
	if _, err := w.Write(b); err != nil {
		return false
	}
	return rc.Flush() == nil
}

var (
	memAvailablePrefix = []byte("MemAvailable:")
	balloonPrefix      = []byte("Balloon:")
)

// readMemAvailBalloon reads MemAvailable and Balloon (in bytes) from a
// /proc/meminfo-formatted file into buf without heap allocations.
// hasBalloon reports whether a Balloon: line was present (Linux 6.16+).
func readMemAvailBalloon(path string, buf []byte) (avail, balloon uint64, hasBalloon bool, err error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, false, err
	}
	defer unix.Close(fd)

	total := 0
	for total < len(buf) {
		n, err := unix.Read(fd, buf[total:])
		if n > 0 {
			total += n
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, 0, false, err
		}
		if n == 0 {
			break
		}
	}

	var gotAvail, gotBalloon bool
	data := buf[:total]
	for len(data) > 0 && (!gotAvail || !gotBalloon) {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line = data[:i]
			data = data[i+1:]
		} else {
			data = nil
		}
		switch {
		case bytes.HasPrefix(line, memAvailablePrefix):
			if kb, ok := parseMemInfoKB(line[len(memAvailablePrefix):]); ok {
				avail = kb << 10
				gotAvail = true
			}
		case bytes.HasPrefix(line, balloonPrefix):
			if kb, ok := parseMemInfoKB(line[len(balloonPrefix):]); ok {
				balloon = kb << 10
				gotBalloon = true
			}
		}
	}
	if !gotAvail {
		return 0, 0, false, errors.New("meminfo: no MemAvailable")
	}
	return avail, balloon, gotBalloon, nil
}

func parseMemInfoKB(b []byte) (uint64, bool) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t') {
		i++
	}
	start := i
	var v uint64
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		v = v*10 + uint64(b[i]-'0')
		i++
	}
	if i == start {
		return 0, false
	}
	return v, true
}
