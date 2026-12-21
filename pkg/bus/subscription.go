// Copyright 2023 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package bus

import (
	"sync"

	"google.golang.org/protobuf/proto"
)

type Subscription[MessageType any] interface {
	Channel() <-chan MessageType
	Close() error
}

// Received is a message with the reply subject it arrived with, empty when it
// had none.
type Received[MessageType proto.Message] struct {
	Message MessageType
	Reply   string
}

func identity[MessageType proto.Message](msg MessageType, _ string) MessageType {
	return msg
}

func received[MessageType proto.Message](msg MessageType, reply string) Received[MessageType] {
	return Received[MessageType]{Message: msg, Reply: reply}
}

type subscription[MessageType proto.Message, Out any] struct {
	sub        Reader
	unanswered func(subject string) MessageType
	wrap       func(msg MessageType, reply string) Out
	c          chan Out
	done       chan struct{}
	complete   chan struct{}
	closeOnce  sync.Once
	closeErr   error
}

func newSubscription[MessageType proto.Message](sub Reader, size int, maxSize int) Subscription[MessageType] {
	return startSubscription(sub, size, maxSize, nil, identity[MessageType])
}

func startSubscription[MessageType proto.Message, Out any](
	sub Reader,
	size int,
	maxSize int,
	unanswered func(subject string) MessageType,
	wrap func(msg MessageType, reply string) Out,
) Subscription[Out] {
	s := &subscription[MessageType, Out]{
		sub:        sub,
		unanswered: unanswered,
		wrap:       wrap,
		c:          make(chan Out, size),
		done:       make(chan struct{}),
		complete:   make(chan struct{}),
	}
	go s.forward(maxSize)
	return s
}

func (s *subscription[MessageType, Out]) forward(maxSize int) {
	defer close(s.complete)
	defer close(s.c)

	read := func() (b []byte, subject, reply string, ok bool) {
		b, ok = s.sub.Read()
		return
	}
	if ir, ok := s.sub.(InboxReader); ok && s.unanswered != nil {
		read = func() ([]byte, string, string, bool) {
			b, subject, ok := ir.ReadInbox()
			return b, subject, "", ok
		}
	} else if rr, ok := s.sub.(ReplyReader); ok {
		read = func() ([]byte, string, string, bool) {
			b, reply, ok := rr.ReadReply()
			return b, "", reply, ok
		}
	}

	for {
		b, subject, reply, ok := read()
		if !ok {
			return
		}

		var msg MessageType
		if len(b) == 0 && subject != "" {
			msg = s.unanswered(subject)
		} else {
			p, err := Deserialize(b, maxSize)
			if err != nil {
				continue
			}
			if msg, ok = p.(MessageType); !ok {
				continue
			}
		}

		select {
		case s.c <- s.wrap(msg, reply):
		case <-s.done:
			return
		}
	}
}

func (s *subscription[MessageType, Out]) Channel() <-chan Out {
	return s.c
}

func (s *subscription[MessageType, Out]) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
		s.closeErr = s.sub.Close()
		<-s.complete
	})
	return s.closeErr
}
