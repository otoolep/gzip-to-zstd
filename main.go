package main

import (
	"compress/gzip"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"

	"github.com/klauspost/compress/zstd"
)

// countingReader wraps an io.Reader and counts bytes read.
type countingReader struct {
	r io.Reader
	n int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += int64(n)
	return n, err
}

// countingWriter wraps an io.Writer and counts bytes written.
type countingWriter struct {
	w io.Writer
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

func main() {
	mode := flag.String("mode", "", "server or client (required)")
	addr := flag.String("addr", "localhost:9876", "address to listen/connect")
	codec := flag.String("codec", "gzip", "compression codec: gzip or zstd")
	file := flag.String("file", "", "file to read (client) or write (server, default /dev/null)")
	level := flag.Int("level", -1, "compression level (-1 for codec default)")
	flag.Parse()

	if *mode == "" {
		fmt.Fprintf(os.Stderr, "Usage: %s --mode server|client [flags]\n", os.Args[0])
		flag.PrintDefaults()
		os.Exit(1)
	}

	switch *mode {
	case "server":
		if *file == "" {
			*file = "/dev/null"
		}
		runServer(*addr, *file)
	case "client":
		if *file == "" {
			log.Fatal("--file is required for client mode")
		}
		runClient(*addr, *codec, *file, *level)
	default:
		log.Fatalf("unknown mode %q, expected server or client", *mode)
	}
}

func runServer(addr, outPath string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	fmt.Printf("server listening on %s\n", ln.Addr())

	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		handleConn(conn, outPath)
	}
}

func handleConn(conn net.Conn, outPath string) {
	defer conn.Close()
	remote := conn.RemoteAddr()
	fmt.Printf("connection from %s\n", remote)

	// Read codec header: 2-byte big-endian length + codec name.
	var nameLen uint16
	if err := binary.Read(conn, binary.BigEndian, &nameLen); err != nil {
		log.Printf("[%s] read header length: %v", remote, err)
		return
	}
	nameBuf := make([]byte, nameLen)
	if _, err := io.ReadFull(conn, nameBuf); err != nil {
		log.Printf("[%s] read header name: %v", remote, err)
		return
	}
	codec := string(nameBuf)
	fmt.Printf("[%s] codec: %s\n", remote, codec)

	// Counting reader sits between raw conn and decompressor.
	cr := &countingReader{r: conn}

	var decompReader io.Reader
	switch codec {
	case "gzip":
		gr, err := gzip.NewReader(cr)
		if err != nil {
			log.Printf("[%s] gzip.NewReader: %v", remote, err)
			return
		}
		defer gr.Close()
		decompReader = gr
	case "zstd":
		zr, err := zstd.NewReader(cr)
		if err != nil {
			log.Printf("[%s] zstd.NewReader: %v", remote, err)
			return
		}
		defer zr.Close()
		decompReader = zr
	default:
		log.Printf("[%s] unknown codec %q", remote, codec)
		return
	}

	outFile, err := os.Create(outPath)
	if err != nil {
		log.Printf("[%s] create output: %v", remote, err)
		return
	}
	defer outFile.Close()

	start := time.Now()
	decompBytes, err := io.Copy(outFile, decompReader)
	elapsed := time.Since(start)
	if err != nil {
		log.Printf("[%s] copy: %v", remote, err)
		return
	}

	compressedBytes := cr.n
	printStats("server", codec, decompBytes, compressedBytes, elapsed)
}

func runClient(addr, codec, filePath string, level int) {
	f, err := os.Open(filePath)
	if err != nil {
		log.Fatalf("open file: %v", err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		log.Fatalf("stat file: %v", err)
	}
	originalSize := fi.Size()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		log.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Write codec header: 2-byte big-endian length + codec name.
	codecBytes := []byte(codec)
	if err := binary.Write(conn, binary.BigEndian, uint16(len(codecBytes))); err != nil {
		log.Fatalf("write header length: %v", err)
	}
	if _, err := conn.Write(codecBytes); err != nil {
		log.Fatalf("write header name: %v", err)
	}

	// Counting writer sits between raw conn and compressor.
	cw := &countingWriter{w: conn}

	var compWriter io.WriteCloser
	switch codec {
	case "gzip":
		var gl int
		if level == -1 {
			gl = gzip.DefaultCompression
		} else {
			gl = level
		}
		gw, err := gzip.NewWriterLevel(cw, gl)
		if err != nil {
			log.Fatalf("gzip.NewWriterLevel: %v", err)
		}
		compWriter = gw
	case "zstd":
		opts := []zstd.EOption{}
		if level != -1 {
			opts = append(opts, zstd.WithEncoderLevel(zstd.EncoderLevel(level)))
		}
		zw, err := zstd.NewWriter(cw, opts...)
		if err != nil {
			log.Fatalf("zstd.NewWriter: %v", err)
		}
		compWriter = zw
	default:
		log.Fatalf("unknown codec %q, expected gzip or zstd", codec)
	}

	start := time.Now()
	if _, err := io.Copy(compWriter, f); err != nil {
		log.Fatalf("copy: %v", err)
	}
	if err := compWriter.Close(); err != nil {
		log.Fatalf("close compressor: %v", err)
	}
	elapsed := time.Since(start)

	compressedBytes := cw.n
	printStats("client", codec, originalSize, compressedBytes, elapsed)
}

func printStats(role, codec string, originalBytes, compressedBytes int64, elapsed time.Duration) {
	ratio := float64(compressedBytes) / float64(originalBytes) * 100
	origMB := float64(originalBytes) / (1024 * 1024)
	compMB := float64(compressedBytes) / (1024 * 1024)
	secs := elapsed.Seconds()

	fmt.Printf("\n=== %s stats (%s) ===\n", role, codec)
	fmt.Printf("original:     %.2f MiB\n", origMB)
	fmt.Printf("compressed:   %.2f MiB (%.1f%%)\n", compMB, ratio)
	fmt.Printf("wall time:    %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("throughput:   %.2f MiB/s (original)  %.2f MiB/s (compressed)\n",
		origMB/secs, compMB/secs)
}
