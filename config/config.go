package config

import (
	"github.com/spf13/viper"
)

var ShunyaConfigs *ShunyaDBConfig

type ShunyaDBConfig struct {
	Host                      string `mapstructure:"host"`
	Port                      int    `mapstructure:"port"`
	WALDir                    string `mapstructure:"wal_dir"`
	WALShouldFsync            bool   `mapstructure:"wal_should_fsync"`
	WALBufSyncIntervalMillis  int    `mapstructure:"wal_flush_interval_millis"`
	WALMaxSegmentSize         int    `mapstructure:"wal_max_segment_size"`
	WALWriteBufferSize        int    `mapstructure:"wal_write_buffer_size"`
	MemTableType              string `mapstructure:"mem_table_type"`
	DataDir                   string `mapstructure:"data_dir"`
	ManifestDir               string `mapstructure:"manifest_dir"`
	SSTWriteBufferSize        int    `mapstructure:"sst_write_buffer_size"`
	FlushQueueSize            int    `mapstructure:"max_flush_queue_size"`
	IdleFlushIntervalMs       int    `mapstructure:"idle_flush_interval_ms"`
	ManifestWriteBufferSize   int    `mapstructure:"manifest_write_buffer_size"`
	MaxSSTLevel               int    `mapstructure:"max_sst_levels"`
	OpenSstLRUSize            int    `mapstructure:"open_sst_cache_size"`
	BlockCacheSizeByte        int    `mapstructure:"block_cache_size_byte"`
	SSTIndexCacheSizeByte     int    `mapstructure:"sst_index_cache_size"`
	SSTableFlushThresholdByte int    `mapstructure:"sst_flush_threshold_bytes"`
	L0FileThreshold           int    `mapstructure:"l0_file_threshold"`
	LnSizeThresholdMultiplier int    `mapstructure:"ln_size_threshold_multiplier"`
	CompactionStrategy        string `mapstructure:"compaction_strategy"`
	CompactionQueueSize       int    `mapstructure:"compaction_queue_size"`
	CompactionCleanIntervalMs int    `mapstructure:"compaction_clean_interval_ms"`
}

func InitConfig() {
	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	// checks the below paths for config.yaml file
	viper.AddConfigPath("../")
	viper.AddConfigPath("/etc/shunyaDB")

	err := viper.ReadInConfig()
	if err != nil {
		panic(err)
	}

	if err := viper.Unmarshal(&ShunyaConfigs); err != nil {
		panic(err)
	}
}
