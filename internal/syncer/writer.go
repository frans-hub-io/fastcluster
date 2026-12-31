// Copyright The FastCluster Authors.
// SPDX-License-Identifier: Apache-2.0

package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// writer is the only way of the syncer to write to the host, so every write is paid for, whatever its kind. A write waits
// for its turn unless its context is urgent: then the request is not sent, and the answer is a delayedError with the time to
// come back. Nothing sleeps here. A delete waits only when it is patient.
type writer struct {
	client.Client
	budget *Budget
}

type writeOptions struct {
	urgent  bool
	patient bool
	part    string
}

type writeOptionsKey struct{}

func optionsOf(ctx context.Context) writeOptions {
	o, _ := ctx.Value(writeOptionsKey{}).(writeOptions)
	return o
}

// urgent marks a write that pays but does not wait: what closes something, what a running Pod needs to go on, and the
// record of the database. Use it only where a developer cannot repeat the write without one that waits in between.
func urgent(ctx context.Context) context.Context {
	o := optionsOf(ctx)
	o.urgent = true
	return context.WithValue(ctx, writeOptionsKey{}, o)
}

// patient marks a delete that waits for its turn like a change: one that only shortens the time of an object that is
// going already.
func patient(ctx context.Context) context.Context {
	o := optionsOf(ctx)
	o.patient = true
	return context.WithValue(ctx, writeOptionsKey{}, o)
}

// part gives a part of an object a turn of its own, so that it does not wait behind changes of the rest.
func part(ctx context.Context, name string) context.Context {
	o := optionsOf(ctx)
	o.part = "/" + name
	return context.WithValue(ctx, writeOptionsKey{}, o)
}

func (w writer) write(ctx context.Context, obj client.Object, do func() error) error {
	o, kind := optionsOf(ctx), kindOf(obj)
	key, size, now := turnKey(kind, obj.GetName())+o.part, sizeOf(obj), time.Now()
	if o.urgent {
		w.budget.charge(w.budget.price(size), now)
	} else if wait := w.budget.wait(key, size, now); wait > 0 {
		return &delayedError{kind, wait}
	}
	err := do()
	stored := max(size, sizeOf(obj))
	writeMetric.WithLabelValues(kind).Observe(float64(stored))
	if err != nil {
		if !o.urgent {
			w.budget.failed(key, size, now)
		}
		return err
	}
	// The answer has what the host added, such as the managed fields.
	w.budget.charge(stored-size, now)
	return nil
}

func (w writer) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return w.write(ctx, obj, func() error { return w.Client.Create(ctx, obj, opts...) })
}

func (w writer) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return w.write(ctx, obj, func() error { return w.Client.Update(ctx, obj, opts...) })
}

func (w writer) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	return w.write(ctx, obj, func() error { return w.Client.Patch(ctx, obj, patch, opts...) })
}

func (w writer) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if !optionsOf(ctx).patient {
		ctx = urgent(ctx)
	}
	return w.write(ctx, obj, func() error { return w.Client.Delete(ctx, obj, opts...) })
}

var errUnpaid = errors.New("this request has no price")

// DeleteAllOf is not used.
func (w writer) DeleteAllOf(context.Context, client.Object, ...client.DeleteAllOfOption) error {
	return errUnpaid
}

// Apply is not used.
func (w writer) Apply(context.Context, runtime.ApplyConfiguration, ...client.ApplyOption) error {
	return errUnpaid
}

func (w writer) Status() client.SubResourceWriter { return w.SubResource("status") }

func (w writer) SubResource(name string) client.SubResourceClient {
	return subWriter{w.Client.SubResource(name), w, name}
}

type subWriter struct {
	client.SubResourceClient
	writer writer
	name   string
}

func (s subWriter) Create(ctx context.Context, obj, sub client.Object, opts ...client.SubResourceCreateOption) error {
	return s.writer.write(part(ctx, s.name), obj, func() error { return s.SubResourceClient.Create(ctx, obj, sub, opts...) })
}

func (s subWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return s.writer.write(part(ctx, s.name), obj, func() error { return s.SubResourceClient.Update(ctx, obj, opts...) })
}

func (s subWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return s.writer.write(part(ctx, s.name), obj, func() error { return s.SubResourceClient.Patch(ctx, obj, patch, opts...) })
}

func (s subWriter) Apply(context.Context, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
	return errUnpaid
}

func turnKey(kind, hostName string) string { return kind + "/" + hostName }

func kindOf(obj client.Object) string {
	if m, ok := obj.(*metav1.PartialObjectMetadata); ok {
		return m.Kind
	}
	return reflect.TypeOf(obj).Elem().Name()
}

// sizeOf is close to what the database stores.
func sizeOf(obj client.Object) int {
	if o, ok := obj.(interface{ Size() int }); ok {
		return o.Size()
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return writeUnit
	}
	return len(data)
}

// noteDelayed is one text for all objects, so that repeated Events are joined.
var noteDelayed = fmt.Sprintf("this cluster writes to the host faster than the host takes it (%d KiB per second); this change arrives there later", writeRate>>10)

func isDelayed(err error) bool {
	var delayed *delayedError
	return errors.As(err, &delayed)
}

// later turns the answer to a write that waits into the time to look again. It is no error, so nothing backs off.
func later(ctx context.Context, err error) (time.Duration, bool) {
	var delayed *delayedError
	if !errors.As(err, &delayed) {
		return 0, false
	}
	markUnsynced(ctx)
	delayedMetric.WithLabelValues(delayed.kind).Inc()
	return max(delayed.wait, time.Millisecond), true
}

// paced looks again when the turn of a write has come. No controller needs to know about turns.
func paced(inner reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
		result, err := inner.Reconcile(ctx, req)
		if wait, ok := later(ctx, err); ok {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		return result, err
	})
}
