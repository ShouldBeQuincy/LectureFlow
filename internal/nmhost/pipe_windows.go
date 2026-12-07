// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Named pipes are opened for overlapped I/O. Go associates the read handle
// with its completion port, giving reads deadlines and Close cancellation.
// The duplicate write handle belongs to the same file object and cannot be
// associated with another completion port; pipeConn drives its writes with
// separate overlapped operations. ConnectNamedPipe is driven before handoff.

const pipeBuffer = 64 << 10
const pipeWriteChunk = pipeBuffer

func currentUserSID() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String(), nil
}

// pipeSecurity allows the current user only (ext-brief §4: D:P(A;;GA;;;SID)).
func pipeSecurity() (*windows.SecurityAttributes, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid + ")")
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}, nil
}

func createPipeInstance(name string, sa *windows.SecurityAttributes, first bool) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS)
	return windows.CreateNamedPipe(p, flags, mode, windows.PIPE_UNLIMITED_INSTANCES, pipeBuffer, pipeBuffer, 0, sa)
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeConn is one end of a pipe connection.
type pipeConn struct {
	File        *os.File
	write       *os.File
	closeOnce   sync.Once
	writeMu     sync.Mutex
	writeOV     *windows.Overlapped // stable address until the pending write finishes
	stateMu     sync.Mutex
	writeBy     time.Time
	closed      atomic.Bool
	addr        pipeAddr
	cancelWrite func(windows.Handle, *windows.Overlapped) error
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }

func (c *pipeConn) Read(p []byte) (int, error)        { return c.File.Read(p) }
func (c *pipeConn) SetReadDeadline(t time.Time) error { return c.File.SetReadDeadline(t) }
func (c *pipeConn) SetWriteDeadline(t time.Time) error {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	c.writeBy = t
	return nil
}
func (c *pipeConn) SetDeadline(t time.Time) error {
	if err := c.File.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

// Write uses a private overlapped operation. The duplicate handle shares the
// read handle's file object, so a second os.File cannot join Go's IOCP. The
// event's low bit keeps this completion off that IOCP; a short wait also lets
// deadline changes and Close cancel a write already in progress.
func (c *pipeConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(ev)
	h := windows.Handle(c.write.Fd())
	ov := c.writeOV
	var pin runtime.Pinner
	pin.Pin(&p[0])
	defer pin.Unpin() // only after GetOverlappedResult has observed completion
	defer runtime.KeepAlive(p)
	written := 0
	for written < len(p) {
		if c.closed.Load() {
			return written, net.ErrClosed
		}
		c.stateMu.Lock()
		by := c.writeBy
		c.stateMu.Unlock()
		if !by.IsZero() && !time.Now().Before(by) {
			return written, os.ErrDeadlineExceeded
		}
		end := min(written+pipeWriteChunk, len(p))
		if err := windows.ResetEvent(ev); err != nil {
			return written, err
		}
		*ov = windows.Overlapped{HEvent: windows.Handle(uintptr(ev) | 1)}
		n, err := c.writeChunk(h, ov, ev, p[written:end])
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, fmt.Errorf("nmhost: zero-length pipe write")
		}
	}
	return written, nil
}

// writeChunk is called under writeMu with its buffer pinned. Bounded writes
// allow completed operations to be counted even if a later one is cancelled.
func (c *pipeConn) writeChunk(h windows.Handle, ov *windows.Overlapped, ev windows.Handle, p []byte) (int, error) {
	var n uint32
	err := windows.WriteFile(h, p, &n, ov)
	if err == nil {
		return int(n), nil
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return int(n), err
	}
	for {
		c.stateMu.Lock()
		by := c.writeBy
		c.stateMu.Unlock()
		closed := c.closed.Load()
		expired := !by.IsZero() && !time.Now().Before(by)
		if closed || expired {
			_ = c.cancelPendingWrite(h, ov)
			// The kernel must finish touching both ov and p before either returns.
			resultErr := windows.GetOverlappedResult(h, ov, &n, true)
			if c.closed.Load() {
				return int(n), net.ErrClosed
			}
			if resultErr == nil {
				return int(n), nil // completion won the race with the deadline
			}
			return int(n), os.ErrDeadlineExceeded
		}
		wait := uint32(20)
		if !by.IsZero() {
			if ms := time.Until(by).Milliseconds(); ms < int64(wait) {
				wait = uint32(max(ms, 1))
			}
		}
		status, waitErr := windows.WaitForSingleObject(ev, wait)
		if waitErr != nil {
			_ = c.cancelPendingWrite(h, ov)
			_ = windows.GetOverlappedResult(h, ov, &n, true)
			return int(n), waitErr
		}
		if status == windows.WAIT_OBJECT_0 {
			err = windows.GetOverlappedResult(h, ov, &n, false)
			if c.closed.Load() {
				return int(n), net.ErrClosed
			}
			return int(n), err
		}
		if status != uint32(windows.WAIT_TIMEOUT) {
			_ = c.cancelPendingWrite(h, ov)
			_ = windows.GetOverlappedResult(h, ov, &n, true)
			return int(n), fmt.Errorf("nmhost: wait for pipe write: status %d", status)
		}
	}
}

func (c *pipeConn) cancelPendingWrite(h windows.Handle, ov *windows.Overlapped) error {
	if c.cancelWrite != nil {
		return c.cancelWrite(h, ov)
	}
	return windows.CancelIoEx(h, ov)
}
func (c *pipeConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		_ = windows.CancelIoEx(windows.Handle(c.write.Fd()), nil)
		err = c.File.Close()
		c.writeMu.Lock()
		if e := c.write.Close(); err == nil {
			err = e
		}
		c.writeMu.Unlock()
	})
	return err
}

func newPipeConn(h windows.Handle, name string) (net.Conn, error) {
	process, err := windows.GetCurrentProcess()
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	var write windows.Handle
	if err := windows.DuplicateHandle(process, h, process, &write, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	// os.File owns both handles; Write uses the duplicate directly so Go's
	// runtime never shares its file offset between the reader and writer.
	return &pipeConn{File: os.NewFile(uintptr(h), name), write: os.NewFile(uintptr(write), name), writeOV: new(windows.Overlapped), addr: pipeAddr(name)}, nil
}

type pipeListener struct {
	name    string
	sa      *windows.SecurityAttributes
	closeEv windows.Handle
	closed  atomic.Bool

	acceptMu sync.Mutex // one Accept at a time; guards next, ov, ev
	next     windows.Handle
	// ov is on the heap (a field of the listener) because the kernel keeps
	// its address while ConnectNamedPipe is pending.
	ov *windows.Overlapped
	ev windows.Handle
}

func listenPipe(name string) (net.Listener, error) {
	sa, err := pipeSecurity()
	if err != nil {
		return nil, fmt.Errorf("nmhost: pipe security: %w", err)
	}
	h, err := createPipeInstance(name, sa, true)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, ErrInUse
		}
		return nil, fmt.Errorf("nmhost: create pipe: %w", err)
	}
	closeEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		windows.CloseHandle(closeEv)
		return nil, err
	}
	return &pipeListener{name: name, sa: sa, closeEv: closeEv, next: h, ov: new(windows.Overlapped), ev: ev}, nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }

func (l *pipeListener) Accept() (net.Conn, error) {
	l.acceptMu.Lock()
	defer l.acceptMu.Unlock()
	for {
		if l.closed.Load() {
			return nil, net.ErrClosed
		}
		h := l.next
		l.next = windows.InvalidHandle
		if h == windows.InvalidHandle || h == 0 {
			var err error
			if h, err = createPipeInstance(l.name, l.sa, false); err != nil {
				return nil, fmt.Errorf("nmhost: create pipe: %w", err)
			}
		}
		ok, err := l.connect(h)
		if l.closed.Load() {
			windows.CloseHandle(h)
			return nil, net.ErrClosed
		}
		// Keep the old instance alive until its replacement exists, including
		// when a client disconnected before ConnectNamedPipe completed.
		nh, createErr := createPipeInstance(l.name, l.sa, false)
		if createErr == nil {
			l.next = nh
		}
		if err != nil {
			windows.CloseHandle(h)
			if createErr != nil {
				return nil, fmt.Errorf("nmhost: create pipe: %w", createErr)
			}
			if errors.Is(err, windows.ERROR_NO_DATA) || errors.Is(err, windows.ERROR_BROKEN_PIPE) {
				continue // the client came and went
			}
			return nil, fmt.Errorf("nmhost: connect pipe: %w", err)
		}
		if !ok {
			windows.CloseHandle(h)
			if createErr != nil {
				return nil, fmt.Errorf("nmhost: create pipe: %w", createErr)
			}
			continue
		}
		if createErr != nil {
			windows.CloseHandle(h)
			return nil, fmt.Errorf("nmhost: create pipe: %w", createErr)
		}
		c, err := newPipeConn(h, l.name)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
}

// connect waits for a client on h, or for Close.
func (l *pipeListener) connect(h windows.Handle) (bool, error) {
	*l.ov = windows.Overlapped{HEvent: l.ev}
	if err := windows.ResetEvent(l.ev); err != nil {
		return false, err
	}
	err := windows.ConnectNamedPipe(h, l.ov)
	switch {
	case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED):
		return true, nil
	case errors.Is(err, windows.ERROR_IO_PENDING):
	default:
		return false, err
	}
	idx, err := windows.WaitForMultipleObjects([]windows.Handle{l.ev, l.closeEv}, false, windows.INFINITE)
	if err != nil || idx != windows.WAIT_OBJECT_0 {
		windows.CancelIoEx(h, l.ov)
		var n uint32
		windows.GetOverlappedResult(h, l.ov, &n, true)
		if err != nil {
			return false, err
		}
		return false, net.ErrClosed
	}
	var n uint32
	if err := windows.GetOverlappedResult(h, l.ov, &n, false); err != nil {
		return false, err
	}
	return true, nil
}

func (l *pipeListener) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	windows.SetEvent(l.closeEv)
	l.acceptMu.Lock() // Accept has returned
	defer l.acceptMu.Unlock()
	if l.next != windows.InvalidHandle && l.next != 0 {
		windows.CloseHandle(l.next)
		l.next = windows.InvalidHandle
	}
	windows.CloseHandle(l.ev)
	windows.CloseHandle(l.closeEv)
	return nil
}

func dialPipe(ctx context.Context, name string) (net.Conn, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	for {
		// SECURITY_IDENTIFICATION: the server may learn who we are, never
		// act as us.
		h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			if err := checkPipeServer(h); err != nil {
				windows.CloseHandle(h)
				return nil, err
			}
			c, err := newPipeConn(h, name)
			if err != nil {
				return nil, err
			}
			return c, nil
		}
		switch {
		case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
			return nil, ErrNotListening
		case errors.Is(err, windows.ERROR_PIPE_BUSY):
			// Every instance is taken for a moment: the server is creating
			// the next one.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			// A pipe of that name whose DACL shuts us out: not ours.
			return nil, ErrForeign
		default:
			return nil, &fs.PathError{Op: "dial", Path: name, Err: err}
		}
	}
}

// checkPipeServer refuses a pipe whose server the host must not hand
// cookies to (security review L5): another user's process, or one of ours
// that runs below medium integrity or in an AppContainer (a sandboxed
// process may create a pipe of our name before LectureFlow starts). Any
// step that fails counts as untrusted: ErrForeign.
func checkPipeServer(h windows.Handle) error {
	theirs, err := serverTokenOf(h)
	if err != nil {
		return ErrForeign
	}
	ours, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return ErrForeign
	}
	return trustPipeServer(theirs, ours.User.Sid)
}

// pipeServerToken is what a client learns about the process serving a
// pipe.
type pipeServerToken struct {
	user *windows.SID
	// integrity is the RID of the token's mandatory label
	// (mandatoryMediumRID and so on).
	integrity    uint32
	appContainer bool
}

// Mandatory label RIDs (winnt.h SECURITY_MANDATORY_*_RID) and the token
// information class TokenIsAppContainer, which golang.org/x/sys/windows
// does not name.
const (
	mandatoryUntrustedRID = 0x0000
	mandatoryLowRID       = 0x1000
	mandatoryMediumRID    = 0x2000
	mandatoryHighRID      = 0x3000
	tokenIsAppContainer   = windows.TokenLogonSid + 1 // 29
)

// trustPipeServer: the server runs as ourUser, at medium integrity or
// above, outside any AppContainer.
func trustPipeServer(theirs pipeServerToken, ourUser *windows.SID) error {
	switch {
	case theirs.user == nil || ourUser == nil || !windows.EqualSid(theirs.user, ourUser):
		return ErrForeign
	case theirs.integrity < mandatoryMediumRID:
		return ErrForeign
	case theirs.appContainer:
		return ErrForeign
	}
	return nil
}

// serverTokenOf reads the token of the process serving pipe h:
// GetNamedPipeServerProcessId, OpenProcess with
// PROCESS_QUERY_LIMITED_INFORMATION, OpenProcessToken. A variable so tests
// can stand in for the server.
var serverTokenOf = func(h windows.Handle) (pipeServerToken, error) {
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		return pipeServerToken{}, fmt.Errorf("nmhost: pipe server: %w", err)
	}
	ph, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return pipeServerToken{}, err
	}
	defer windows.CloseHandle(ph)
	var tok windows.Token
	if err := windows.OpenProcessToken(ph, windows.TOKEN_QUERY, &tok); err != nil {
		return pipeServerToken{}, err
	}
	defer tok.Close()
	return readPipeServerToken(tok)
}

// readPipeServerToken reads the user, the integrity level and whether tok
// is an AppContainer token.
func readPipeServerToken(tok windows.Token) (pipeServerToken, error) {
	var out pipeServerToken
	u, err := tok.GetTokenUser()
	if err != nil {
		return out, err
	}
	out.user = u.User.Sid
	b, err := tokenInformation(tok, windows.TokenIntegrityLevel, 64)
	if err != nil {
		return out, err
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&b[0]))
	sid := label.Label.Sid
	if sid == nil || !sid.IsValid() {
		return out, errors.New("nmhost: token without an integrity level")
	}
	// The SID is backed by the token information buffer. Read its final RID
	// directly; x/sys/windows SubAuthority uses uintptr arithmetic that
	// checkptr rejects for this buffer under the race detector.
	header := unsafe.Slice((*byte)(unsafe.Pointer(sid)), 8)
	count := int(header[1])
	if count == 0 || count > 15 {
		return out, errors.New("nmhost: token without an integrity level")
	}
	data := unsafe.Slice((*byte)(unsafe.Pointer(sid)), 8+count*4)
	out.integrity = binary.LittleEndian.Uint32(data[8+(count-1)*4:])
	var ac uint32
	var n uint32
	if err := windows.GetTokenInformation(tok, tokenIsAppContainer, (*byte)(unsafe.Pointer(&ac)), uint32(unsafe.Sizeof(ac)), &n); err != nil {
		return out, err
	}
	out.appContainer = ac != 0
	return out, nil
}

// tokenInformation is GetTokenInformation into a buffer that grows as
// needed (the returned slice keeps the SIDs it points to alive).
func tokenInformation(tok windows.Token, class uint32, size int) ([]byte, error) {
	n := uint32(size)
	for {
		b := make([]byte, n)
		err := windows.GetTokenInformation(tok, class, &b[0], uint32(len(b)), &n)
		if err == nil {
			return b, nil
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || n <= uint32(len(b)) {
			return nil, err
		}
	}
}

// ownedByCurrentUser: Unix sockets on Windows are only used by tests (the
// app uses the named pipe); their directory is private to the test.
func ownedByCurrentUser(fs.FileInfo) bool { return true }
