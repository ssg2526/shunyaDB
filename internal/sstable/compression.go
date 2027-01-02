package sstable

import (
	"github.com/klauspost/compress/zstd"
	constants "github.com/ssg2526/shunyaDB/internal/common"
)

var blockEncoder *zstd.Encoder
var blockDecoder *zstd.Decoder

func InitCompression(compressionType constants.CompressionType) error {
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		return err
	}
	blockDecoder = decoder

	if compressionType == constants.ZSTD {
		encoder, err := zstd.NewWriter(nil)
		if err != nil {
			return err
		}
		blockEncoder = encoder
	} else if compressionType == constants.NONE {
		blockEncoder = nil
	}

	return nil
}

func compressBlock(marshalledData []byte, compressedBuff []byte) []byte {
	if blockEncoder != nil {
		compressedBytes := blockEncoder.EncodeAll(marshalledData, compressedBuff[:0])
		return compressedBytes
	}
	return marshalledData
}

func decompressBlock(compressedBytes []byte, dstByteBuff []byte) ([]byte, error) {
	if blockDecoder != nil {
		dstByteBuff, err := blockDecoder.DecodeAll(compressedBytes, dstByteBuff)
		if err != nil {
			return nil, err
		}
		return dstByteBuff, nil
	}
	return compressedBytes, nil
}
