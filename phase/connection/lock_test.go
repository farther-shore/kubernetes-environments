package connection

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Whoever changes who uses a shared connector holds its lock. The lock
// holds between two copies of the operator, not only inside one.
func TestConnectorLockHoldsBetweenOperators(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()
	now := time.Now()

	held, unlockA, err := Lock(ctx, c, "connectors", "net-lock", "operator-a", now)
	if err != nil || !held {
		t.Fatalf("first Lock = %v, %v", held, err)
	}
	// Another operator is refused while the lock is fresh...
	other := make(chan bool)
	go func() {
		held, unlock, err := lockAs(ctx, c, "operator-b", now.Add(time.Minute))
		unlock()
		other <- held && err == nil
	}()
	select {
	case got := <-other:
		// Inside one process the second caller waits its turn; here it
		// must not have got the lock while A holds it.
		if got {
			t.Fatal("a second operator took a lock that was held")
		}
	case <-time.After(300 * time.Millisecond):
		// Waiting behind the in-process lock: also not holding it.
	}
	unlockA()
	select {
	case <-other:
	case <-time.After(5 * time.Second):
		t.Fatal("the second caller never got its turn")
	}

	// ...and refused through the Lease alone, when it is another process.
	lease := &coordinationv1.Lease{}
	held, unlockA, _ = Lock(ctx, c, "connectors", "net-lock", "operator-a", now)
	if !held {
		t.Fatal("the lock was not given back")
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "connectors", Name: "net-lock"}, lease); err != nil || *lease.Spec.HolderIdentity != "operator-a" {
		t.Fatalf("the Lease does not name its holder: %+v, %v", lease.Spec, err)
	}
	if held, err := leaseOnly(ctx, c, "operator-b", now.Add(time.Minute)); held || err != nil {
		t.Errorf("another process took a fresh lock: %v, %v", held, err)
	}
	// A holder that went silent loses it once the lock ran out.
	if held, err := leaseOnly(ctx, c, "operator-b", now.Add(lockDuration+time.Second)); !held || err != nil {
		t.Errorf("a lock whose holder went silent was not taken over: %v, %v", held, err)
	}
	// A's late unlock must not give away what is now B's.
	unlockA()
	if err := c.Get(ctx, client.ObjectKey{Namespace: "connectors", Name: "net-lock"}, lease); err != nil || *lease.Spec.HolderIdentity != "operator-b" {
		t.Errorf("unlocking gave away someone else's lock: %v", err)
	}
}

func lockAs(ctx context.Context, c client.Client, who string, now time.Time) (bool, func(), error) {
	return Lock(ctx, c, "connectors", "net-lock", who, now)
}

// leaseOnly takes the lock as another process would: past this process's
// own in-memory lock, which the test holds.
func leaseOnly(ctx context.Context, c client.Client, who string, now time.Time) (bool, error) {
	saved := connectorLocks.locks
	connectorLocks.mu.Lock()
	connectorLocks.locks = nil
	connectorLocks.mu.Unlock()
	held, unlock, err := Lock(ctx, c, "connectors", "net-lock", who, now)
	_ = unlock // kept: the Lease stays B's for the caller to look at
	connectorLocks.mu.Lock()
	connectorLocks.locks = saved
	connectorLocks.mu.Unlock()
	return held, err
}

// Many callers at once: never two inside.
func TestConnectorLockIsExclusive(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	var inside, most, entered atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				held, unlock, err := Lock(context.Background(), c, "connectors", "busy-lock", "operator", time.Now())
				if err != nil {
					t.Error(err)
				}
				if held {
					entered.Add(1)
					if n := inside.Add(1); n > most.Load() {
						most.Store(n)
					}
					time.Sleep(time.Millisecond)
					inside.Add(-1)
				}
				unlock()
				if held {
					return
				}
			}
			t.Errorf("caller %d never got the lock", i)
		}()
	}
	wg.Wait()
	if most.Load() != 1 || entered.Load() != 20 {
		t.Errorf("%d callers were inside at once (want 1); %d of 20 got in", most.Load(), entered.Load())
	}
}
