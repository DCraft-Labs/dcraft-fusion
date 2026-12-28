package main

// Connectors for Kafka, Redpanda, Kinesis, MQTT and files in cloud storage and on SFTP servers. Add one blank import per connector.
import (
	_ "dcraft/platform/internal/connect/files"
	_ "dcraft/platform/internal/connect/kafka"
	_ "dcraft/platform/internal/connect/kinesis"
	_ "dcraft/platform/internal/connect/mqtt"
)
