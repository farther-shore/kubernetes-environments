package connection

import (
	"context"
	"os"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/farther-shore/kubernetes-environments/phase"
)

// A shared connector is created when its first user arrives and removed
// when its last one leaves. Two environments doing those two things at the
// same moment must not interleave: the one leaving would count the users,
// find none, and delete a connector the one arriving had just started to
// use. So whoever changes who uses a connector, or removes it, holds the
// connector's lock while doing so.
//
// The lock is a Lease next to the connector, so that it also holds between
// two copies of the operator (during an upgrade, or when one of them has
// lost its leadership and has not noticed yet), with a lock inside this
// process in front of it so that the operator does not wait for itself.

// lockDuration is how long a lock is honoured after its holder went silent.
// It is longer than any one call into the phase may take.
const lockDuration = 5 * time.Minute

var (
	connectorLocks keyedLocks
	// holder identifies this process among everything that takes locks.
	holder = func() string {
		host, _ := os.Hostname()
		return host + "_" + string(uuid.NewUUID())
	}()
)

// keyedLocks is one lock per key inside this process.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (k *keyedLocks) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*sync.Mutex{}
	}
	l := k.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		k.locks[key] = l
	}
	k.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Lock takes the lock named name in a namespace for the process identified
// by holder. held is false when someone else holds it: the caller comes
// back later. unlock gives the lock back and is never nil.
func Lock(ctx context.Context, c client.Client, namespace, name, holder string, now time.Time) (held bool, unlock func(), err error) {
	unlockLocal := connectorLocks.lock(namespace + "/" + name)
	release := func() {}
	defer func() {
		if !held {
			unlockLocal()
			unlock = func() {}
			return
		}
		unlock = func() {
			release()
			unlockLocal()
		}
	}()

	wanted := coordinationv1.LeaseSpec{
		HolderIdentity:       ptr.To(holder),
		LeaseDurationSeconds: ptr.To(int32(lockDuration.Seconds())),
		RenewTime:            &metav1.MicroTime{Time: now},
	}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: wanted}
	release = func() {
		// Given back only if it is still ours. Failing to is not an
		// error: the lock runs out by itself.
		current := &coordinationv1.Lease{}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if c.Get(ctx, client.ObjectKeyFromObject(lease), current) == nil && ptr.Deref(current.Spec.HolderIdentity, "") == holder {
			_ = c.Delete(ctx, current, client.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion})
		}
	}
	err = c.Create(ctx, lease)
	if err == nil {
		return true, nil, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return false, nil, err
	}
	current := &coordinationv1.Lease{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(lease), current); err != nil {
		// Given back in the meantime: next time.
		return false, nil, client.IgnoreNotFound(err)
	}
	if ptr.Deref(current.Spec.HolderIdentity, "") != holder {
		duration := time.Duration(ptr.Deref(current.Spec.LeaseDurationSeconds, int32(lockDuration.Seconds()))) * time.Second
		if current.Spec.RenewTime != nil && now.Before(current.Spec.RenewTime.Add(duration)) {
			return false, nil, nil
		}
	}
	// Ours already, or its holder went silent: taken over, which only
	// works if nobody else did so first.
	current.Spec = wanted
	if err := c.Update(ctx, current); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return false, nil, nil
		}
		return false, nil, err
	}
	return true, nil, nil
}

// lockConnector takes the lock of a shared connector. busy is set when it
// is held elsewhere.
func (w *work) lockConnector(key, network string) (unlock func(), busy *waiting, err error) {
	held, unlock, err := Lock(w.ctx, w.req.Client, w.Namespace, "connector-"+phase.DNSName(key, 40)+"-lock", holder, time.Now())
	if err != nil {
		return unlock, nil, err
	}
	if !held {
		busy = wait("waiting for another change to the connector of network %q to finish", network)
		busy.after = 2 * time.Second
	}
	return unlock, busy, nil
}
