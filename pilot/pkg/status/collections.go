// Copyright Istio Authors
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

// Package ingress provides a read-only view of Kubernetes ingress resources
// as an ingress rule configuration type store

package status

import (
	"strconv"
	"sync"

	schematypes "istio.io/istio/pkg/config/schema/kubetypes"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/log"
	"istio.io/istio/pkg/slices"
)

// Use a separate identity for each activation so an in-flight handler from a previous
// activation cannot enqueue on either the old or the current queue.
type activeStatusQueue struct{ Queue }

// StatusCollections stores a variety of collections that can write status.
// These can be fed into a queue which can be dynamically changed (to handle leader election)
type StatusCollections struct {
	mu            sync.Mutex
	registrations []func(*activeStatusQueue) krt.HandlerRegistration
	active        []krt.HandlerRegistration
	queue         *activeStatusQueue
}

func (s *StatusCollections) UnsetQueue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsetQueue()
}

func (s *StatusCollections) unsetQueue() {
	s.queue = nil
	for _, act := range s.active {
		act.UnregisterHandler()
	}
	s.active = nil
}

func (s *StatusCollections) SetQueue(queue Queue) []krt.Syncer {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsetQueue()
	s.queue = &activeStatusQueue{queue}
	s.active = slices.Map(s.registrations, func(subscribe func(*activeStatusQueue) krt.HandlerRegistration) krt.HandlerRegistration {
		return subscribe(s.queue)
	})
	return slices.Map(s.active, func(e krt.HandlerRegistration) krt.Syncer {
		return e
	})
}

// RegisterStatus takes a status collection and registers it to be managed by the status queue.
// krt.ObjectWithStatus, in theory, can contain anything in the "object" field. This function requires it to contain
// the current live *status*, and a passed in getStatus to extract it from the object.
// It will then compare the live status to the desired status to determine whether to write or not.
func RegisterStatus[I controllers.Object, IS any](
	s *StatusCollections,
	statusCol krt.StatusCollection[I, IS],
	getStatus func(I) IS,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registrations = append(s.registrations, func(queue *activeStatusQueue) krt.HandlerRegistration {
		return statusCol.Register(func(o krt.Event[krt.ObjectWithStatus[I, IS]]) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.queue != queue {
				return
			}

			// A queued event may be older than the collection's current desired status.
			latest := o.Latest()
			if current := statusCol.GetKey(latest.ResourceName()); current != nil {
				reconcileStatus(queue.Queue, *current, controllers.EventUpdate, getStatus)
			} else if o.Event == controllers.EventDelete {
				reconcileStatus(queue.Queue, latest, o.Event, getStatus)
			}
		})
	})
}

func reconcileStatus[I controllers.Object, IS any](
	statusWriter Queue,
	desired krt.ObjectWithStatus[I, IS],
	event controllers.EventType,
	getStatus func(I) IS,
) {
	if krt.Equal(getStatus(desired.Obj), desired.Status) {
		// We want the same status we already have! No need for a write so skip this.
		// Note: the Equals() function on ObjectWithStatus does not compare these. It only compares "old live + desired" == "new live + desired".
		// So if either the live OR the desired status changes, this callback will trigger.
		// Here, we do smarter filtering and can just check whether we meet the desired state.
		log.Debugf("suppress change for %v %v", desired.ResourceName(), desired.Obj.GetResourceVersion())
		return
	}
	wanted := &desired.Status
	if event == controllers.EventDelete {
		// if the object is being deleted, we should not reset status
		var empty IS
		wanted = &empty
	}
	enqueueStatus(statusWriter, desired.Obj, wanted)
	log.Debugf("Enqueued status update for %v %v: %v", desired.ResourceName(), desired.Obj.GetResourceVersion(), wanted)
}

func enqueueStatus[T any](sw Queue, obj controllers.Object, ws T) {
	// TODO: this is a bit awkward since the status controller is reading from crdstore. I suppose it works -- it just means
	// we cannot remove Gateway API types from there.
	res := Resource{
		GroupVersionResource: schematypes.GvrFromObject(obj),
		Namespace:            obj.GetNamespace(),
		Name:                 obj.GetName(),
		Generation:           strconv.FormatInt(obj.GetGeneration(), 10),
	}
	sw.EnqueueStatusUpdateResource(ws, res)
}
