package main

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const version = "0.1.0"

type config struct {
	listen   string
	connect  string
	token    string
	interval time.Duration
	maxBytes int
	verbose  bool
}

type wireMessage struct {
	Nonce string `json:"nonce"`
	Data  string `json:"data"`
}

type clipMessage struct {
	Text string `json:"text"`
}

type peer struct {
	conn net.Conn
	send chan string
	done chan struct{}
}

type app struct {
	cfg         config
	key         [32]byte
	mu          sync.Mutex
	localText   string
	writtenText string
	peers       map[*peer]struct{}
}

func main() {
	cfg := parseFlags()
	if cfg.token == "" {
		cfg.token = os.Getenv("GOCLIP_TOKEN")
	}
	if cfg.token == "" {
		fatalf("missing token: pass --token or set GOCLIP_TOKEN")
	}
	if cfg.listen == "" && cfg.connect == "" {
		fatalf("choose --listen :8377 on one computer or --connect host:8377 on the other")
	}

	a := &app{
		cfg:   cfg,
		key:   sha256.Sum256([]byte(cfg.token)),
		peers: make(map[*peer]struct{}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if cfg.listen != "" {
		go a.listen(ctx, cfg.listen)
	}
	if cfg.connect != "" {
		go a.connectLoop(ctx, cfg.connect)
	}

	log.Printf("go-clip %s started on %s/%s", version, runtime.GOOS, runtime.GOARCH)
	a.watchClipboard(ctx)
}

func parseFlags() config {
	var cfg config
	flag.StringVar(&cfg.listen, "listen", "", "listen address, for example :8377 or 0.0.0.0:8377")
	flag.StringVar(&cfg.connect, "connect", "", "peer address to connect to, for example 100.64.1.2:8377")
	flag.StringVar(&cfg.token, "token", "", "shared secret token; can also be set with GOCLIP_TOKEN")
	flag.DurationVar(&cfg.interval, "interval", 700*time.Millisecond, "clipboard polling interval")
	flag.IntVar(&cfg.maxBytes, "max-bytes", 256*1024, "maximum UTF-8 clipboard size to sync")
	flag.BoolVar(&cfg.verbose, "verbose", false, "log clipboard sync events")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		os.Exit(0)
	}
	return cfg
}

func (a *app) watchClipboard(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			text, err := readClipboard(ctx)
			if err != nil {
				if a.cfg.verbose {
					log.Printf("clipboard read failed: %v", err)
				}
				continue
			}
			if len(text) > a.cfg.maxBytes {
				if a.cfg.verbose {
					log.Printf("skipping clipboard larger than --max-bytes")
				}
				continue
			}
			a.mu.Lock()
			changed := text != "" && text != a.localText && text != a.writtenText
			if changed {
				a.localText = text
			}
			a.mu.Unlock()
			if changed {
				if a.cfg.verbose {
					log.Printf("sending clipboard text (%d bytes)", len(text))
				}
				a.broadcast(text, nil)
			}
		}
	}
}

func (a *app) listen(ctx context.Context, addr string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fatalf("listen failed: %v", err)
	}
	log.Printf("listening on %s", ln.Addr())
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("accept failed: %v", err)
			continue
		}
		a.addPeer(conn)
	}
}

func (a *app) connectLoop(ctx context.Context, addr string) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		if err != nil {
			log.Printf("connect to %s failed: %v", addr, err)
			sleepContext(ctx, 3*time.Second)
			continue
		}
		p := a.addPeer(conn)
		<-p.done
		sleepContext(ctx, 2*time.Second)
	}
}

func (a *app) addPeer(conn net.Conn) *peer {
	p := &peer{
		conn: conn,
		send: make(chan string, 32),
		done: make(chan struct{}),
	}
	a.mu.Lock()
	a.peers[p] = struct{}{}
	a.mu.Unlock()
	log.Printf("peer connected: %s", conn.RemoteAddr())
	go a.readPeer(p)
	go a.writePeer(p)
	return p
}

func (a *app) removePeer(p *peer) {
	a.mu.Lock()
	if _, ok := a.peers[p]; ok {
		delete(a.peers, p)
		close(p.send)
		close(p.done)
		_ = p.conn.Close()
		log.Printf("peer disconnected: %s", p.conn.RemoteAddr())
	}
	a.mu.Unlock()
}

func (a *app) readPeer(p *peer) {
	scanner := bufio.NewScanner(p.conn)
	scanner.Buffer(make([]byte, 64*1024), a.cfg.maxBytes*2)
	for scanner.Scan() {
		text, err := a.decryptLine(scanner.Text())
		if err != nil {
			log.Printf("dropping invalid peer message: %v", err)
			continue
		}
		if len(text) > a.cfg.maxBytes {
			log.Printf("dropping peer message larger than --max-bytes")
			continue
		}
		a.mu.Lock()
		duplicate := text == "" || text == a.localText || text == a.writtenText
		if !duplicate {
			a.writtenText = text
			a.localText = text
		}
		a.mu.Unlock()
		if duplicate {
			continue
		}
		if err := writeClipboard(context.Background(), text); err != nil {
			log.Printf("clipboard write failed: %v", err)
			continue
		}
		if a.cfg.verbose {
			log.Printf("received clipboard text (%d bytes)", len(text))
		}
		a.broadcast(text, p)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("peer read failed: %v", err)
	}
	a.removePeer(p)
}

func (a *app) writePeer(p *peer) {
	w := bufio.NewWriter(p.conn)
	for text := range p.send {
		line, err := a.encryptLine(text)
		if err != nil {
			log.Printf("encrypt failed: %v", err)
			continue
		}
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			break
		}
		if err := w.Flush(); err != nil {
			break
		}
	}
	a.removePeer(p)
}

func (a *app) broadcast(text string, except *peer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for p := range a.peers {
		if p == except {
			continue
		}
		select {
		case p.send <- text:
		default:
			log.Printf("peer send queue full, dropping update for %s", p.conn.RemoteAddr())
		}
	}
}

func (a *app) encryptLine(text string) (string, error) {
	block, err := aes.NewCipher(a.key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	payload, err := json.Marshal(clipMessage{Text: text})
	if err != nil {
		return "", err
	}
	msg := wireMessage{
		Nonce: base64.StdEncoding.EncodeToString(nonce),
		Data:  base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, payload, nil)),
	}
	out, err := json.Marshal(msg)
	return string(out), err
}

func (a *app) decryptLine(line string) (string, error) {
	var msg wireMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return "", err
	}
	nonce, err := base64.StdEncoding.DecodeString(msg.Nonce)
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(msg.Data)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(a.key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	payload, err := gcm.Open(nil, nonce, data, nil)
	if err != nil {
		return "", err
	}
	var clip clipMessage
	if err := json.Unmarshal(payload, &clip); err != nil {
		return "", err
	}
	return clip.Text, nil
}

func readClipboard(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "windows":
		out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", "Get-Clipboard -Raw").Output()
		return strings.TrimRight(string(out), "\r\n"), err
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			if text, err := commandOutput(ctx, "wl-paste", "--no-newline"); err == nil {
				return text, nil
			}
		}
		if text, err := commandOutput(ctx, "xclip", "-selection", "clipboard", "-out"); err == nil {
			return text, nil
		}
		return commandOutput(ctx, "xsel", "--clipboard", "--output")
	default:
		return "", fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
}

func writeClipboard(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "windows":
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", "Set-Clipboard -Value ([Console]::In.ReadToEnd())")
		cmd.Stdin = strings.NewReader(text)
		return cmd.Run()
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			if err := commandInput(ctx, "wl-copy", text); err == nil {
				return nil
			}
		}
		if err := commandInput(ctx, "xclip", text, "-selection", "clipboard", "-in"); err == nil {
			return nil
		}
		return commandInput(ctx, "xsel", text, "--clipboard", "--input")
	default:
		return fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
}

func commandOutput(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimRight(string(out), "\r\n"), err
}

func commandInput(ctx context.Context, name string, input string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	return cmd.Run()
}

func sleepContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "go-clip: "+format+"\n", args...)
	os.Exit(1)
}
