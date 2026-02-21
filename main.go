package main

import (
	"compress/gzip"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"time"

	kgzip "github.com/klauspost/compress/gzip"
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

// syntheticReader generates compressible data on the fly.
// It produces log-like text lines. The entropy parameter (0.0–1.0) controls
// how much of each line is random bytes vs structured/repetitive content.
// At 0.0 the output is highly repetitive; at 1.0 it's mostly random.
type syntheticReader struct {
	remaining int64
	entropy   float64
	rng       *rand.Rand
	buf       []byte // leftover bytes from last generated chunk
}

var logLevels = []string{"INFO", "DEBUG", "WARN", "ERROR", "TRACE"}
var logMessages = []string{
	"request completed successfully",
	"connection established to upstream server",
	"cache miss for key, fetching from database",
	"processing batch job for user account",
	"health check passed all validations",
	"retrying operation after transient failure",
	"configuration reloaded from disk",
	"session expired for inactive client",
	"index rebuild completed for table",
	"rate limit threshold approaching for endpoint",
}

func newSyntheticReader(totalBytes int64, entropy float64, seed uint64) *syntheticReader {
	return &syntheticReader{
		remaining: totalBytes,
		entropy:   entropy,
		rng:       rand.New(rand.NewPCG(seed, seed^0xdeadbeef)),
	}
}

func (sr *syntheticReader) Read(p []byte) (int, error) {
	if sr.remaining <= 0 && len(sr.buf) == 0 {
		return 0, io.EOF
	}

	// Fill from leftover buffer first.
	if len(sr.buf) == 0 {
		sr.buf = sr.generateChunk()
	}

	n := copy(p, sr.buf)
	sr.buf = sr.buf[n:]
	return n, nil
}

func (sr *syntheticReader) generateChunk() []byte {
	// Generate a batch of log lines (~4KB at a time).
	var chunk []byte
	for len(chunk) < 4096 && sr.remaining > 0 {
		line := sr.generateLine()
		if int64(len(line)) > sr.remaining {
			line = line[:sr.remaining]
		}
		sr.remaining -= int64(len(line))
		chunk = append(chunk, line...)
	}
	return chunk
}

func (sr *syntheticReader) generateLine() []byte {
	// Structured part: timestamp + level + message template
	ts := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).
		Add(time.Duration(sr.rng.Int64N(365*24)) * time.Hour).
		Add(time.Duration(sr.rng.Int64N(3600)) * time.Second)
	level := logLevels[sr.rng.IntN(len(logLevels))]
	msg := logMessages[sr.rng.IntN(len(logMessages))]
	reqID := sr.rng.Int64N(100000)

	structured := fmt.Sprintf("%s %s [req=%05d] %s",
		ts.Format("2006-01-02T15:04:05Z"), level, reqID, msg)

	// Mix in random bytes based on entropy.
	// entropy=0: line is purely structured text
	// entropy=1: append as many random bytes as structured bytes
	randLen := int(float64(len(structured)) * sr.entropy)
	if randLen > 0 {
		noise := make([]byte, randLen)
		for i := range noise {
			noise[i] = byte(32 + sr.rng.IntN(95)) // printable ASCII
		}
		structured += " " + string(noise)
	}

	return []byte(structured + "\n")
}

// newCompressor returns a compressing WriteCloser for the given codec.
func newCompressor(w io.Writer, codec string, level int) io.WriteCloser {
	switch codec {
	case "gzip":
		gl := gzip.DefaultCompression
		if level != -1 {
			gl = level
		}
		gw, err := gzip.NewWriterLevel(w, gl)
		if err != nil {
			log.Fatalf("gzip.NewWriterLevel: %v", err)
		}
		return gw
	case "kgzip":
		gl := kgzip.DefaultCompression
		if level != -1 {
			gl = level
		}
		gw, err := kgzip.NewWriterLevel(w, gl)
		if err != nil {
			log.Fatalf("kgzip.NewWriterLevel: %v", err)
		}
		return gw
	case "zstd":
		opts := []zstd.EOption{}
		if level != -1 {
			opts = append(opts, zstd.WithEncoderLevel(zstd.EncoderLevel(level)))
		}
		zw, err := zstd.NewWriter(w, opts...)
		if err != nil {
			log.Fatalf("zstd.NewWriter: %v", err)
		}
		return zw
	default:
		log.Fatalf("unknown codec %q, expected gzip, kgzip, or zstd", codec)
		return nil
	}
}

type readCloser struct {
	io.Reader
	close func()
}

func (rc *readCloser) Close() error { rc.close(); return nil }

// newDecompressor returns a decompressing ReadCloser for the given codec.
func newDecompressor(r io.Reader, codec string) io.ReadCloser {
	switch codec {
	case "gzip":
		gr, err := gzip.NewReader(r)
		if err != nil {
			log.Fatalf("gzip.NewReader: %v", err)
		}
		return gr
	case "kgzip":
		gr, err := kgzip.NewReader(r)
		if err != nil {
			log.Fatalf("kgzip.NewReader: %v", err)
		}
		return gr
	case "zstd":
		zr, err := zstd.NewReader(r)
		if err != nil {
			log.Fatalf("zstd.NewReader: %v", err)
		}
		return &readCloser{Reader: zr, close: zr.Close}
	default:
		log.Fatalf("unknown codec %q, expected gzip, kgzip, or zstd", codec)
		return nil
	}
}

func main() {
	mode := flag.String("mode", "", "server or client (required)")
	addr := flag.String("addr", "localhost:9876", "address to listen/connect")
	codec := flag.String("codec", "gzip", "compression codec: gzip, kgzip (klauspost), or zstd")
	file := flag.String("file", "", "file to read (client) or write (server, default /dev/null)")
	level := flag.Int("level", -1, "compression level (-1 for codec default)")
	gen := flag.Float64("gen", 0, "generate synthetic data of this size in GB (client only, replaces --file)")
	entropy := flag.Float64("entropy", 0.3, "entropy level 0.0-1.0 for generated data (0=repetitive, 1=random)")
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
		if *gen > 0 {
			runClientGen(*addr, *codec, *level, *gen, *entropy)
		} else {
			if *file == "" {
				log.Fatal("--file or --gen is required for client mode")
			}
			runClient(*addr, *codec, *file, *level)
		}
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
	decompReader := newDecompressor(cr, codec)
	defer decompReader.Close()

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
	compWriter := newCompressor(cw, codec, level)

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

func runClientGen(addr, codec string, level int, sizeGB, entropy float64) {
	totalBytes := int64(sizeGB * 1024 * 1024 * 1024)
	src := newSyntheticReader(totalBytes, entropy, uint64(time.Now().UnixNano()))

	fmt.Printf("generating %.2f GiB of synthetic data (entropy=%.2f)\n", sizeGB, entropy)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		log.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Write codec header.
	codecBytes := []byte(codec)
	if err := binary.Write(conn, binary.BigEndian, uint16(len(codecBytes))); err != nil {
		log.Fatalf("write header length: %v", err)
	}
	if _, err := conn.Write(codecBytes); err != nil {
		log.Fatalf("write header name: %v", err)
	}

	cw := &countingWriter{w: conn}
	compWriter := newCompressor(cw, codec, level)

	start := time.Now()
	if _, err := io.Copy(compWriter, src); err != nil {
		log.Fatalf("copy: %v", err)
	}
	if err := compWriter.Close(); err != nil {
		log.Fatalf("close compressor: %v", err)
	}
	elapsed := time.Since(start)

	printStats("client", codec, totalBytes, cw.n, elapsed)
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
