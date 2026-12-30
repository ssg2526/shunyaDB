package server

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"

	"github.com/ssg2526/shunyaDB/config"
	constants "github.com/ssg2526/shunyaDB/internal/common"
	"github.com/ssg2526/shunyaDB/internal/storage"
)

const (
	maxMessageSize    = 64 << 20
	initialBufferSize = 4096
	dropBufferSize    = 1 << 20
)

type Command int

const (
	GET Command = iota
	SET
	DEL
	RANGE
)

type CommandData struct {
	op     uint16
	key    []byte
	endKey []byte
	value  []byte
	limit  int
	params []byte
}

func Start() {
	config.InitConfig()
	storageEngine, err := storage.InitStorage()
	if err != nil {
		slog.Error("error while initializing storage", "err", err)
		panic("couldn't initialize storage")
	}
	addr := net.JoinHostPort(config.ShunyaConfigs.Host, strconv.Itoa(config.ShunyaConfigs.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("error while starting the Shunya server", "err", err)
		return
	}
	slog.Info("Shunya server started at", "addr", addr)
	Serve(ln, storageEngine)
}

// Serve handles every connection accepted on ln until ln is closed.
func Serve(ln net.Listener, storageEngine *storage.Storage) {
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			slog.Error("error while accepting connection", "err", err)
			continue
		}
		go handleConnection(conn, storageEngine)
	}
}

func handleConnection(conn net.Conn, storageEngine *storage.Storage) {
	defer conn.Close()

	buff := make([]byte, 0, initialBufferSize)
	for {
		var header [4]byte
		// io ReadFull reads the whole length to fill the buffer
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return
		}
		frameSize := binary.LittleEndian.Uint32(header[:])
		if frameSize > maxMessageSize {
			slog.Warn("frame too large, closing connection", "size", frameSize, "max", maxMessageSize)
			return
		}
		if cap(buff) < int(frameSize) {
			buff = make([]byte, frameSize)
		}
		buff = buff[:frameSize]

		bytesRed, err := io.ReadFull(conn, buff)
		if err != nil {
			slog.Error("read error:", "err", err)
			break
		}
		var returnVal []byte
		commandData, err := parseAndValidateCommand(buff[:bytesRed])
		if err != nil {
			returnVal = []byte("command failed")
		} else if returnVal, err = executeCommand(commandData, storageEngine); err != nil {
			returnVal = []byte("ERR " + err.Error())
		}
		if err := writeFrame(conn, returnVal); err != nil {
			slog.Error("error while sending ack", "err", err)
			return
		}

		if cap(buff) > dropBufferSize {
			buff = make([]byte, 0, initialBufferSize)
		}
	}
}

func parseAndValidateCommand(inputBytes []byte) (*CommandData, error) {
	byteSplitParts := bytes.Fields(inputBytes)
	if len(byteSplitParts) == 0 {
		return nil, errors.New("empty command")
	}

	command := string(bytes.ToLower(byteSplitParts[0]))
	switch command {
	case "get":
		if len(byteSplitParts) != 2 {
			return nil, errors.New("invalid get command")
		}

		return &CommandData{
			op:     uint16(GET),
			key:    byteSplitParts[1],
			value:  nil,
			params: nil,
		}, nil

	case "set":
		if len(byteSplitParts) != 3 {
			return nil, errors.New("invalid set command")
		}

		return &CommandData{
			op:     uint16(SET),
			key:    byteSplitParts[1],
			value:  byteSplitParts[2],
			params: nil,
		}, nil

	case "del":
		if len(byteSplitParts) != 2 {
			return nil, errors.New("invalid del command")
		}

		return &CommandData{
			op:     uint16(DEL),
			key:    byteSplitParts[1],
			value:  nil,
			params: nil,
		}, nil

	case "range":
		if len(byteSplitParts) != 3 && len(byteSplitParts) != 4 {
			return nil, errors.New("invalid range command")
		}
		limit, err := strconv.Atoi(string(byteSplitParts[len(byteSplitParts)-1]))
		if err != nil || limit <= 0 {
			return nil, errors.New("invalid range limit")
		}
		var endKey []byte
		if len(byteSplitParts) == 4 {
			endKey = byteSplitParts[2]
		}

		return &CommandData{
			op:     uint16(RANGE),
			key:    byteSplitParts[1],
			endKey: endKey,
			limit:  limit,
		}, nil

	default:
		return nil, errors.New("unknown command")
	}
}

func executeCommand(commandData *CommandData, storage *storage.Storage) ([]byte, error) {
	if commandData.op == uint16(GET) {
		value, err := storage.Get(commandData.key)
		if err != nil {
			return nil, err
		}
		if value == nil {
			return []byte("(nil)"), nil
		}
		return value, nil
	} else if commandData.op == uint16(SET) {
		if err := storage.Put(commandData.key, commandData.value); err != nil {
			return nil, err
		}
		return []byte("OK"), nil
	} else if commandData.op == uint16(DEL) {
		if err := storage.Del(commandData.key); err != nil {
			return nil, err
		}
		return []byte("OK"), nil
	} else if commandData.op == uint16(RANGE) {
		resp := storage.Range(commandData.key, commandData.endKey, commandData.limit)
		if resp.Err != nil {
			return nil, resp.Err
		}
		return encodeRangeResponse(resp), nil
	}
	return []byte("Failed"), nil
}

func encodeRangeResponse(resp constants.RangeResponse) []byte {
	var out bytes.Buffer
	for _, d := range resp.Data {
		out.Write(d.Key)
		out.WriteByte(' ')
		out.Write(d.Value)
		out.WriteByte('\n')
	}
	if resp.ContinuationToken != nil {
		out.WriteString("NEXT ")
		out.Write(resp.ContinuationToken.Key)
		out.WriteByte('\n')
	} else {
		out.WriteString("END\n")
	}
	return out.Bytes()
}

func writeFrame(conn net.Conn, payload []byte) error {
	var header [4]byte
	binary.LittleEndian.PutUint32(header[:], uint32(len(payload)))
	// net.Buffers can take 2 slices and pass in a single syscall and no copy is needed
	bufs := net.Buffers{header[:], payload}
	_, err := bufs.WriteTo(conn)
	return err
}
