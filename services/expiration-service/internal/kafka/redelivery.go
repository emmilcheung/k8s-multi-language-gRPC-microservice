package kafka

import (
	"fmt"
	"time"

	confluent "github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"go.uber.org/zap"
)

// redeliveryDelay is how long a partition rests before a record that the .dlq
// did not accept is read again.
const redeliveryDelay = 5 * time.Second

// partitionController is the part of confluent.Consumer needed to read a record again.
type partitionController interface {
	Assignment() ([]confluent.TopicPartition, error)
	Pause(partitions []confluent.TopicPartition) error
	Resume(partitions []confluent.TopicPartition) error
	SeekPartitions(partitions []confluent.TopicPartition) ([]confluent.TopicPartition, error)
}

type heldRecord struct {
	position confluent.TopicPartition
	until    time.Time
}

// heldPartitions tracks partitions stopped at a record that could not be
// dead-lettered. Committing any later record of such a partition would lose it,
// so the partition is paused while the others carry on, then rewound to that
// record. Only the poll loop uses it, so it needs no lock.
type heldPartitions map[string]heldRecord

func partitionKey(tp confluent.TopicPartition) string {
	return fmt.Sprintf("%s/%d", *tp.Topic, tp.Partition)
}

// hold pauses the record's partition so that nothing after the record is read.
func (h heldPartitions) hold(c partitionController, msg *confluent.Message, log *zap.Logger) {
	position := msg.TopicPartition
	if err := c.Pause([]confluent.TopicPartition{position}); err != nil {
		log.Error("kafka consumer: pause failed", zap.Error(err))
	}
	h[partitionKey(position)] = heldRecord{position: position, until: time.Now().Add(redeliveryDelay)}
}

// forget drops the hold once the partition's record has been dealt with.
func (h heldPartitions) forget(position confluent.TopicPartition) {
	delete(h, partitionKey(position))
}

// release rewinds and resumes the partitions whose rest is over. A partition
// stays paused until the rewind succeeds. A revoked partition needs no rewind:
// its next owner starts from the committed offset.
func (h heldPartitions) release(c partitionController, log *zap.Logger) {
	for key, held := range h {
		if time.Now().Before(held.until) {
			continue
		}
		positions := []confluent.TopicPartition{held.position}
		if assigned(c, key) {
			sought, err := c.SeekPartitions(positions)
			if err == nil && len(sought) > 0 {
				err = sought[0].Error
			}
			if err != nil {
				log.Error("kafka consumer: seek failed, partition stays paused",
					zap.String("partition", key), zap.Error(err))
				held.until = time.Now().Add(redeliveryDelay)
				h[key] = held
				continue
			}
		}
		if err := c.Resume(positions); err != nil {
			log.Error("kafka consumer: resume failed", zap.String("partition", key), zap.Error(err))
		}
		delete(h, key)
	}
}

// assigned reports whether this consumer still owns the partition. When that
// cannot be told, it assumes so: rewinding is the safe choice.
func assigned(c partitionController, key string) bool {
	partitions, err := c.Assignment()
	if err != nil {
		return true
	}
	for _, tp := range partitions {
		if partitionKey(tp) == key {
			return true
		}
	}
	return false
}
