package nats

import (
	"context"

	"github.com/nats-io/nats.go/jetstream"
)

// OrderedConsumerConfig configures an ordered consumer.
type OrderedConsumerConfig struct {
	Stream        string
	FilterSubject string // "" for every subject
	StartSeq      uint64 // 0 = from the beginning
	// PullMaxMessages and PullMaxBytes size the pull requests, 0 for
	// nats.go's defaults. Bigger ones read a whole stream off a remote server
	// in fewer round trips.
	PullMaxMessages int
	PullMaxBytes    int
}

// NewOrderedConsumer consumes a stream into a channel, which is closed when
// the consumer ends: on an error, or once ctx or the returned cancel func is
// canceled.
func NewOrderedConsumer(
	ctx context.Context,
	js jetstream.JetStream,
	cfg OrderedConsumerConfig,
) (<-chan jetstream.Msg, context.CancelFunc, error) {
	var consumerCfg jetstream.OrderedConsumerConfig
	if cfg.FilterSubject != "" {
		consumerCfg.FilterSubjects = []string{cfg.FilterSubject}
	}
	if cfg.StartSeq > 0 {
		consumerCfg.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
		consumerCfg.OptStartSeq = cfg.StartSeq
	}
	cons, err := js.OrderedConsumer(ctx, cfg.Stream, consumerCfg)
	if err != nil {
		return nil, nil, err
	}

	var pullOpts []jetstream.PullMessagesOpt
	if cfg.PullMaxMessages > 0 {
		pullOpts = append(pullOpts, jetstream.PullMaxMessages(cfg.PullMaxMessages))
	}
	if cfg.PullMaxBytes > 0 {
		pullOpts = append(pullOpts, jetstream.PullMaxBytes(cfg.PullMaxBytes))
	}
	iter, err := cons.Messages(pullOpts...)
	if err != nil {
		return nil, nil, err
	}

	cctx, cancel := context.WithCancel(ctx)
	context.AfterFunc(cctx, iter.Stop) // ends a Next waiting on a quiet stream
	ch := make(chan jetstream.Msg, 64)
	go func() {
		defer close(ch)
		defer iter.Stop()
		for {
			msg, err := iter.Next()
			if err != nil {
				return
			}
			select {
			case ch <- msg:
			case <-cctx.Done():
				return
			}
		}
	}()
	return ch, cancel, nil
}
