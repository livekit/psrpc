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

package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/psrpc"
	"github.com/livekit/psrpc/internal"
	"github.com/livekit/psrpc/internal/logger"
	"github.com/livekit/psrpc/pkg/bus"
	"github.com/livekit/psrpc/pkg/info"
	"github.com/livekit/psrpc/pkg/metadata"
)

type AffinityFunc[RequestType proto.Message] func(context.Context, RequestType) float32

type rpcHandlerImpl[RequestType proto.Message, ResponseType proto.Message] struct {
	i *info.RequestInfo

	handler      func(context.Context, RequestType) (ResponseType, error)
	affinityFunc AffinityFunc[RequestType]

	mu          sync.RWMutex
	requestSub  bus.Subscription[bus.Received[*internal.Request]]
	claimSub    bus.Subscription[*internal.ClaimResponse]
	claims      map[string]chan *internal.ClaimResponse
	handling    sync.WaitGroup
	closeOnce   sync.Once
	complete    chan struct{}
	onCompleted func()

	// drained is closed once the run loop has taken every request it will
	// handle, so a close waits for them only when no more can be counted
	drained chan struct{}
}

func newRPCHandler[RequestType proto.Message, ResponseType proto.Message](
	s *RPCServer,
	i *info.RequestInfo,
	svcImpl func(context.Context, RequestType) (ResponseType, error),
	interceptor psrpc.ServerRPCInterceptor,
	affinityFunc AffinityFunc[RequestType],
) (*rpcHandlerImpl[RequestType, ResponseType], error) {

	// Nothing to arbitrate once the queue has chosen, and a declining affinity
	// function would drop the request with no response.
	if i.Queue && affinityFunc != nil {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument,
			"%s: affinity function is not valid on a queue rpc", i.Method)
	}

	ctx := context.Background()

	var requestSub bus.Subscription[bus.Received[*internal.Request]]
	var claimSub bus.Subscription[*internal.ClaimResponse]
	var err error

	if i.Queue {
		requestSub, err = bus.SubscribeQueueWithReply[*internal.Request](
			ctx, s.bus, i.GetRPCChannel(), s.ChannelSize,
		)
	} else {
		requestSub, err = bus.SubscribeWithReply[*internal.Request](
			ctx, s.bus, i.GetRPCChannel(), s.ChannelSize,
		)
	}
	if err != nil {
		return nil, err
	}

	if i.RequireClaim {
		claimSub, err = bus.Subscribe[*internal.ClaimResponse](
			ctx, s.bus, i.GetClaimResponseChannel(), s.ChannelSize,
		)
		if err != nil {
			_ = requestSub.Close()
			return nil, err
		}
	} else {
		claimSub = bus.EmptySubscription[*internal.ClaimResponse]{}
	}

	h := &rpcHandlerImpl[RequestType, ResponseType]{
		i:            i,
		requestSub:   requestSub,
		claimSub:     claimSub,
		claims:       make(map[string]chan *internal.ClaimResponse),
		affinityFunc: affinityFunc,
		drained:      make(chan struct{}),
		complete:     make(chan struct{}),
	}

	if interceptor == nil {
		h.handler = svcImpl
	} else {
		h.handler = func(ctx context.Context, req RequestType) (ResponseType, error) {
			var response ResponseType
			res, err := interceptor(ctx, req, i.RPCInfo, func(ctx context.Context, _ proto.Message) (proto.Message, error) {
				return svcImpl(ctx, req)
			})
			if res != nil {
				response = res.(ResponseType)
			}
			return response, err
		}
	}

	return h, nil
}

func (h *rpcHandlerImpl[RequestType, ResponseType]) run(s *RPCServer) {
	go func() {
		requests := h.requestSub.Channel()
		claims := h.claimSub.Channel()

		for {
			select {
			case <-h.complete:
				return

			case r, ok := <-requests:
				if !ok {
					// Closed while draining: stop selecting it, or the loop spins.
					requests = nil
					close(h.drained)
					continue
				}
				ir := r.Message
				if ir == nil {
					continue
				}
				if o := s.RequestObserver; o != nil {
					o.OnRequestReceived(h.i.RPCInfo)
				}
				if time.Now().UnixNano() < ir.Expiry {
					// counted here, not in the goroutine, so the count is
					// complete once the loop has drained
					h.handling.Add(1)
					go func() {
						defer h.handling.Done()
						if err := h.handleRequest(s, ir, r.Reply); err != nil {
							logger.Error(err, "failed to handle request", "requestID", ir.RequestId)
						}
					}()
				} else if o := s.RequestObserver; o != nil {
					o.OnRequestExpired(h.i.RPCInfo, time.Since(time.Unix(0, ir.Expiry)))
				}

			case claim, ok := <-claims:
				if !ok {
					claims = nil
					continue
				}
				if claim == nil {
					continue
				}
				h.mu.RLock()
				claimChan, ok := h.claims[claim.RequestId]
				h.mu.RUnlock()
				if ok {
					claimChan <- claim
				}
			}
		}
	}()
}

func (h *rpcHandlerImpl[RequestType, ResponseType]) handleRequest(
	s *RPCServer,
	ir *internal.Request,
	reply string,
) error {
	head := &metadata.Header{
		RemoteID: ir.ClientId,
		SentAt:   time.Unix(0, ir.SentAt),
		Metadata: ir.Metadata,
	}
	ctx := metadata.NewContextWithIncomingHeader(context.Background(), head)
	ctx, cancel := context.WithDeadline(ctx, time.Unix(0, ir.Expiry))
	defer cancel()

	req, err := bus.DeserializePayload[RequestType](ir.RawRequest)
	if err != nil {
		var res ResponseType
		err = psrpc.NewError(psrpc.MalformedRequest, err)
		_ = h.sendResponse(s, ctx, ir, reply, res, err)
		return err
	}

	if h.i.RequireClaim {
		if claimed, err := h.claimRequest(s, ctx, ir, reply, req); err != nil {
			return err
		} else if !claimed {
			return nil
		}
	}

	// call handler function and return response
	response, err := h.handler(ctx, req)
	return h.sendResponse(s, ctx, ir, reply, response, err)
}

func (h *rpcHandlerImpl[RequestType, ResponseType]) claimRequest(
	s *RPCServer,
	ctx context.Context,
	ir *internal.Request,
	reply string,
	req RequestType,
) (bool, error) {

	// The queue picked this server, and a caller that says so waits for the
	// response, so there is nothing to negotiate. Older callers need the bid.
	if h.i.Queue && ir.NoClaim {
		if o := s.RequestObserver; o != nil {
			o.OnClaim(h.i.RPCInfo, psrpc.ClaimSkipped, 0)
		}
		return true, nil
	}

	var affinity float32
	if h.affinityFunc != nil {
		affinity = h.affinityFunc(ctx, req)
		if affinity < 0 {
			return false, nil
		}
	} else {
		affinity = 1
	}

	claimResponseChan := make(chan *internal.ClaimResponse, 1)

	h.mu.Lock()
	h.claims[ir.RequestId] = claimResponseChan
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.claims, ir.RequestId)
		h.mu.Unlock()
	}()

	err := s.bus.Publish(ctx, answerChannel(s.Name, ir, reply, info.GetClaimRequestChannel), &internal.ClaimRequest{
		RequestId: ir.RequestId,
		ServerId:  s.ID,
		Affinity:  affinity,
	})
	if err != nil {
		return false, err
	}

	// Measured from bid publication, so wait is the client's decision latency.
	claimedAt := time.Now()
	observeClaim := func(outcome psrpc.ClaimOutcome) {
		if o := s.RequestObserver; o != nil {
			o.OnClaim(h.i.RPCInfo, outcome, time.Since(claimedAt))
		}
	}

	timeout := time.NewTimer(time.Duration(ir.Expiry - time.Now().UnixNano()))
	defer timeout.Stop()

	select {
	case claim := <-claimResponseChan:
		if claim.ServerId == s.ID {
			observeClaim(psrpc.ClaimGranted)
			return true, nil
		} else {
			observeClaim(psrpc.ClaimLostToPeer)
			return false, nil
		}

	case <-timeout.C:
		// Timer is set to request expiry, so this fires only after the client can
		// no longer grant the claim.
		observeClaim(psrpc.ClaimTimedOut)
		return false, nil
	}
}

func (h *rpcHandlerImpl[RequestType, ResponseType]) sendResponse(
	s *RPCServer,
	ctx context.Context,
	ir *internal.Request,
	reply string,
	response proto.Message,
	err error,
) error {
	res := &internal.Response{
		RequestId: ir.RequestId,
		ServerId:  s.ID,
		SentAt:    time.Now().UnixNano(),
	}

	if err != nil {
		var e psrpc.Error

		if errors.As(err, &e) {
			res.Error = e.Error()
			res.Code = string(e.Code())
			res.ErrorDetails = append(res.ErrorDetails, e.DetailsProto()...)
		} else if st, ok := status.FromError(err); ok && st != nil && st.Code() != codes.OK {
			res.Error = st.Message()
			res.Code = string(psrpc.ErrorCodeFromGRPC(st.Code()))
			res.ErrorDetails = append(res.ErrorDetails, st.Proto().Details...)
		} else {
			res.Error = err.Error()
			res.Code = string(psrpc.Unknown)
		}
	} else if response != nil {
		b, err := bus.SerializePayload(response)
		if err != nil {
			res.Error = err.Error()
			res.Code = string(psrpc.MalformedResponse)
		} else {
			res.RawResponse = b
		}
	}

	return s.bus.Publish(ctx, answerChannel(s.Name, ir, reply, info.GetResponseChannel), res)
}

// A caller that listens per request is answered on that request's own response
// channel, bids included, where the broker also reports a request nothing
// received. A broker may rename that channel in transit, so the request's reply
// subject, when present, takes precedence. Older callers are answered on their
// shared channel for the message.
func answerChannel(service string, ir *internal.Request, reply string, shared func(service, clientID string) bus.Channel) bus.Channel {
	if ir.PerRequestReply {
		if reply != "" {
			return bus.Channel{Server: reply}
		}
		return info.GetResponseChannel(service, info.PerRequestClientID(ir.ClientId, ir.RequestId))
	}
	return shared(service, ir.ClientId)
}

func (h *rpcHandlerImpl[RequestType, ResponseType]) close(force bool) {
	h.closeOnce.Do(func() {
		_ = h.requestSub.Close()
		if !force {
			// the requests the loop takes after the close began are counted
			// before it drains, and Wait must not run while one can be added
			<-h.drained
			h.handling.Wait()
		}
		_ = h.claimSub.Close()
		h.onCompleted()
		close(h.complete)
	})
}
