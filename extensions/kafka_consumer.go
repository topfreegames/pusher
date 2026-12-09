/*
 * Copyright (c) 2016 TFG Co <backend@tfgco.com>
 * Author: TFG Co <backend@tfgco.com>
 *
 * Permission is hereby granted, free of charge, to any person obtaining a copy of
 * this software and associated documentation files (the "Software"), to deal in
 * the Software without restriction, including without limitation the rights to
 * use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of
 * the Software, and to permit persons to whom the Software is furnished to do so,
 * subject to the following conditions:
 *
 * The above copyright notice and this permission notice shall be included in all
 * copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
 * IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS
 * FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR
 * COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
 * IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN
 * CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 */

package extensions

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/getsentry/raven-go"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	"github.com/topfreegames/pusher/interfaces"
	"github.com/topfreegames/pusher/util"
)

// KafkaConsumer for getting push requests
type KafkaConsumer struct {
	Topics                         []string
	Brokers                        string
	Consumer                       interfaces.KafkaConsumerClient
	ConsumerGroup                  string
	OffsetResetStrategy            string
	Config                         *viper.Viper
	ChannelSize                    int
	Logger                         *logrus.Logger
	FetchMinBytes                  int
	FetchWaitMaxMs                 int
	msgChan                        chan interfaces.KafkaMessage
	SessionTimeout                 int
	pendingMessagesWG              *sync.WaitGroup
	stopChannel                    chan struct{}
	HandleAllMessagesBeforeExiting bool
	PollWatchdogTimeout            time.Duration
	lastPoll                       atomic.Int64
	exit                           func(int)
}

// NewKafkaConsumer for creating a new KafkaConsumer instance
func NewKafkaConsumer(
	config *viper.Viper,
	logger *logrus.Logger,
	stopChannel chan struct{},
	clientOrNil ...interfaces.KafkaConsumerClient,
) (*KafkaConsumer, error) {
	q := &KafkaConsumer{
		Config:            config,
		Logger:            logger.WithField("source", "extensions.KafkaConsumer").Logger,
		pendingMessagesWG: nil,
		stopChannel:       stopChannel,
		exit:              os.Exit,
	}
	var client interfaces.KafkaConsumerClient
	if len(clientOrNil) == 1 {
		client = clientOrNil[0]
	}
	err := q.configure(client)
	if err != nil {
		return nil, err
	}
	return q, nil
}

func (q *KafkaConsumer) loadConfigurationDefaults() {
	q.Config.SetDefault("queue.topics", []string{"com.games.test"})
	q.Config.SetDefault("queue.brokers", "localhost:9092")
	q.Config.SetDefault("queue.channelSize", 100)
	q.Config.SetDefault("queue.fetch.min.bytes", 1)
	q.Config.SetDefault("queue.fetch.wait.max.ms", 100)
	q.Config.SetDefault("queue.group", "test")
	q.Config.SetDefault("queue.sessionTimeout", 6000)
	q.Config.SetDefault("queue.offsetResetStrategy", "latest")
	q.Config.SetDefault("queue.handleAllMessagesBeforeExiting", true)
	q.Config.SetDefault("queue.pollWatchdogTimeout", 300)
}

func (q *KafkaConsumer) configure(client interfaces.KafkaConsumerClient) error {
	q.loadConfigurationDefaults()
	q.OffsetResetStrategy = q.Config.GetString("queue.offsetResetStrategy")
	q.Brokers = q.Config.GetString("queue.brokers")
	q.ConsumerGroup = q.Config.GetString("queue.group")
	q.SessionTimeout = q.Config.GetInt("queue.sessionTimeout")
	q.FetchMinBytes = q.Config.GetInt("queue.fetch.min.bytes")
	q.FetchWaitMaxMs = q.Config.GetInt("queue.fetch.wait.max.ms")
	q.Topics = q.Config.GetStringSlice("queue.topics")
	q.ChannelSize = q.Config.GetInt("queue.channelSize")
	q.HandleAllMessagesBeforeExiting = q.Config.GetBool("queue.handleAllMessagesBeforeExiting")
	q.PollWatchdogTimeout = time.Duration(q.Config.GetInt("queue.pollWatchdogTimeout")) * time.Second

	q.msgChan = make(chan interfaces.KafkaMessage, q.ChannelSize)

	if q.HandleAllMessagesBeforeExiting {
		var wg sync.WaitGroup
		q.pendingMessagesWG = &wg
	}

	err := q.configureConsumer(client)
	if err != nil {
		return err
	}
	return nil
}

func (q *KafkaConsumer) configureConsumer(client interfaces.KafkaConsumerClient) error {
	l := q.Logger.WithFields(logrus.Fields{
		"method":             "configureConsumer",
		"bootstrap.servers":  q.Brokers,
		"group.id":           q.ConsumerGroup,
		"session.timeout.ms": q.SessionTimeout,
		"fetch.min.bytes":    q.FetchMinBytes,
		"fetch.wait.max.ms":  q.FetchWaitMaxMs,
		"default.topic.config": kafka.ConfigMap{
			"auto.offset.reset": q.OffsetResetStrategy,
		},
		"topics": q.Topics,
	})
	l.Debug("configuring kafka queue extension")

	if client == nil {
		c, err := kafka.NewConsumer(&kafka.ConfigMap{
			"bootstrap.servers":  q.Brokers,
			"group.id":           q.ConsumerGroup,
			"fetch.min.bytes":    q.FetchMinBytes,
			"fetch.wait.max.ms":  q.FetchWaitMaxMs,
			"session.timeout.ms": q.SessionTimeout,
			"enable.auto.commit": true,
			"default.topic.config": kafka.ConfigMap{
				"auto.offset.reset": q.OffsetResetStrategy,
			},
		})
		if err != nil {
			l.WithError(err).Error("error configuring kafka queue")
			return err
		}
		q.Consumer = c
	} else {
		q.Consumer = client
	}
	l.Info("kafka queue configured")
	return nil
}

// PendingMessagesWaitGroup returns the waitGroup that is incremented every time a push is consumed
func (q *KafkaConsumer) PendingMessagesWaitGroup() *sync.WaitGroup {
	return q.pendingMessagesWG
}

// StopConsuming stops consuming messages from the queue
func (q *KafkaConsumer) StopConsuming() {
	close(q.stopChannel)
}

func (q *KafkaConsumer) Pause(topic string) error {
	topicPartitions, err := q.Consumer.Assignment()
	if err != nil {
		return err
	}
	var topicPartitionsToPause []kafka.TopicPartition
	for _, tp := range topicPartitions {
		if *tp.Topic == topic {
			topicPartitionsToPause = append(topicPartitionsToPause, tp)
		}
	}
	if len(topicPartitionsToPause) == 0 {
		return fmt.Errorf("not subscribed to provided topic: %s", topic)
	}
	return q.Consumer.Pause(topicPartitionsToPause)
}

func (q *KafkaConsumer) Resume(topic string) error {
	topicPartitions, err := q.Consumer.Assignment()
	if err != nil {
		return err
	}
	var topicPartitionsToResume []kafka.TopicPartition
	for _, tp := range topicPartitions {
		if *tp.Topic == topic {
			topicPartitionsToResume = append(topicPartitionsToResume, tp)
		}
	}
	if len(topicPartitionsToResume) == 0 {
		return fmt.Errorf("not subscribed to provided topic: %s", topic)
	}
	return q.Consumer.Resume(topicPartitionsToResume)
}

// MessagesChannel returns the channel that will receive all messages got from kafka
func (q *KafkaConsumer) MessagesChannel() *chan interfaces.KafkaMessage {
	return &q.msgChan
}

// ConsumeLoop consume messages from the queue and put in messages to send channel
func (q *KafkaConsumer) ConsumeLoop(ctx context.Context) error {
	l := q.Logger.WithFields(logrus.Fields{
		"method": "ConsumeLoop",
		"topics": q.Topics,
	})

	parsedTopicsLists := make([]string, len(q.Topics))
	for i, t := range q.Topics {
		rgx, err := regexp.Compile(t)
		if err != nil {
			parsedTopicsLists[i] = t
		}
		parsedTopicsLists[i] = rgx.String()
	}

	err := q.Consumer.SubscribeTopics(q.Topics, func(_ *kafka.Consumer, event kafka.Event) error {
		l.WithField("event", event.String()).Debug("got event from Kafka")
		return nil
	})

	if err != nil {
		l.WithError(err).Error("error subscribing to topics")
		return err
	}

	l.Info("successfully subscribed to topics")

	q.lastPoll.Store(time.Now().UnixNano())
	if q.PollWatchdogTimeout > 0 {
		go q.pollWatchdog(ctx)
	}

	//nolint[:gosimple]
	for {
		select {
		case <-q.stopChannel:
			l.Info("stopping kafka consumer")
			return nil
		case <-ctx.Done():
			l.Info("context done. Will stop consuming messages.")
			return nil
		default:
			q.lastPoll.Store(time.Now().UnixNano())
			message, err := q.Consumer.ReadMessage(100 * time.Millisecond)
			if message == nil && err.(kafka.Error).IsTimeout() {
				continue
			}
			if err != nil {
				q.handleError(err)
				continue
			}
			l.Debug("got message from Kafka")
			q.receiveMessage(message.TopicPartition, message.Value)
		}
	}

}

func (q *KafkaConsumer) pollWatchdog(ctx context.Context) {
	ticker := time.NewTicker(q.PollWatchdogTimeout / 10)
	defer ticker.Stop()
	for {
		select {
		case <-q.stopChannel:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			since := time.Since(time.Unix(0, q.lastPoll.Load()))
			if since > q.PollWatchdogTimeout {
				q.Logger.WithFields(logrus.Fields{
					"method":        "pollWatchdog",
					"sinceLastPoll": since.String(),
					"timeout":       q.PollWatchdogTimeout.String(),
				}).Error("consume loop stopped polling Kafka, exiting")
				q.exit(1)
				return
			}
		}
	}
}

func (q *KafkaConsumer) receiveMessage(topicPartition kafka.TopicPartition, value []byte) {
	l := q.Logger.WithFields(logrus.Fields{
		"method":       "receiveMessage",
		"topic":        *topicPartition.Topic,
		"partitionKey": topicPartition.Partition,
		"jsonValue":    string(value),
	})

	l.Debug("Processing received message...")

	if q.pendingMessagesWG != nil {
		q.pendingMessagesWG.Add(1)
	}

	parsed := GetGameAndPlatformFromTopic(*topicPartition.Topic)
	message := interfaces.KafkaMessage{
		Game:     parsed.Game,
		Platform: parsed.Platform,
		Topic:    *topicPartition.Topic,
		Value:    value,
	}

	q.msgChan <- message

	l.Debug("added message to channel")
}

func (q *KafkaConsumer) handleError(err error) {
	l := q.Logger.WithFields(logrus.Fields{
		"method":  "extensions.handleError",
		"brokers": q.Brokers,
	})
	raven.CaptureError(err, map[string]string{
		"version":   util.Version,
		"extension": "kafka-consumer",
	})
	l.WithError(err).Error("Error in Kafka connection.")
}

// Cleanup closes kafka consumer connection
func (q *KafkaConsumer) Cleanup() error {
	if q.Consumer != nil {
		err := q.Consumer.Close()
		if err != nil {
			return err
		}
	}

	return nil
}
