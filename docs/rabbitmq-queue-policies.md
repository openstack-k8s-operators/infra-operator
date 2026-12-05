# RabbitMQ queue policies

RabbitMQ policies are broker-side rules that RabbitMQ matches against queue
names. They are used to bound queue growth, such as adding an expiry to
orphaned transient queues or dropping stale messages.

In an OpenStack control plane, apply policies by creating `RabbitMQPolicy`
resources in the same namespace as the `RabbitMq` cluster. The operator creates
and updates the policy on the broker. The resource is the source of truth;
changes made directly on the broker are not tracked by the operator. The
`RabbitMq` CR does not manage queue policies.

## Applying a policy

| Field | Required | Description |
|-------|----------|-------------|
| `rabbitmqClusterName` | yes | Name of the `RabbitMq` cluster. Cannot be changed after creation. |
| `vhostRef` | no | Name of a `RabbitMQVhost` resource. Defaults to the `/` vhost. |
| `name` | no | Policy name in RabbitMQ. Defaults to the resource name and cannot be changed after creation. |
| `pattern` | yes | Regular expression matched against queue (or exchange) names. |
| `definition` | yes | Policy arguments as key-value pairs, for example `expires`, `message-ttl`, or `max-length`. |
| `priority` | no | Priority of the policy; the higher value wins. Defaults to `0`. |
| `applyTo` | no | `queues`, `exchanges`, or `all`. Defaults to `all`. |

```yaml
apiVersion: rabbitmq.openstack.org/v1beta1
kind: RabbitMQPolicy
metadata:
  name: transient-queue-expiry
spec:
  rabbitmqClusterName: rabbitmq
  pattern: "^reply_.*"
  priority: 0
  applyTo: queues
  definition:
    expires: 3600000
```

Check the result with:

```bash
oc get rabbitmqpolicy
oc describe rabbitmqpolicy transient-queue-expiry   # Ready condition
oc rsh rabbitmq-server-0 rabbitmqctl list_policies -p /
```

Deleting the `RabbitMQPolicy` resource deletes the policy from the broker. A
policy set directly with `rabbitmqctl` is not managed by the operator and is
overwritten when a `RabbitMQPolicy` with the same name is reconciled.

## One policy per queue

RabbitMQ applies at most one regular policy to a queue. It picks the policy
with the highest priority, and when two policies have the same priority the
choice is not deterministic. Two policies that match the same queue therefore
cannot both take effect.

Put every definition for a set of queues in a single `RabbitMQPolicy` instead
of creating several resources with overlapping patterns:

```yaml
spec:
  pattern: "^clear-.*"
  definition:
    message-ttl: 60000
    expires: 1800000
```

Patterns are evaluated by RabbitMQ's regular expression engine, so keep them
anchored and simple. The webhook only checks that the pattern compiles.

**Mirrored clusters.** The operator manages the `ha-all` mirroring policy
(empty pattern, `applyTo: all`, priority `0`) on multi-replica Mirrored
clusters. It matches every queue. A queue policy with the same priority can win
the tie for a queue it matches, and that queue then loses the `ha-mode`
definition. Prefer Quorum clusters, or choose patterns that do not overlap the
queues that must stay mirrored.

## Expiring orphaned transient quorum queues

### Problem

With `spec.queueType: Quorum`, the OpenStack services use
`rabbit_transient_quorum_queue=true`. The transient queues that
`oslo.messaging` and the services create — reply queues, fanout queues, and RPC
server-target queues — are then quorum queues.

Quorum queues are durable and are not deleted when their consumer disconnects,
unlike classic transient queues. Every restart or reconnect of a service
creates a new set of these queues and leaves the old set in place, and nothing
removes them.

Heat makes this visible: each `heat-engine` worker uses a newly generated
`engine_id` UUID as its RPC server identity, producing queues named
`heat-engine-listener.<engine_id>` and `engine_worker.<engine_id>`. A
crash-looping engine therefore adds queues on every restart. Tens of thousands
of orphaned quorum queues have been observed, which can exhaust broker
resources.

`oslo.messaging`'s `rabbit_transient_queues_ttl` sets `x-expires` on reply and
fanout queues only. It does not cover the RPC server-target queues that make up
most of the accumulation.

### Policy

Apply an `expires` policy to the affected queue names. RabbitMQ deletes a
matching queue after it has had no consumer for the configured time in
milliseconds. A queue in active use has a consumer and is not affected.

```yaml
apiVersion: rabbitmq.openstack.org/v1beta1
kind: RabbitMQPolicy
metadata:
  name: transient-queue-expiry
spec:
  rabbitmqClusterName: rabbitmq
  pattern: '^(reply_.*|.*_fanout_.*|.*\.[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$'
  priority: 0
  applyTo: queues
  definition:
    expires: 3600000
```

This pattern matches:

- `reply_*` and `*_fanout_*` — the `oslo.messaging` reply and fanout queues.
- `*.<uuid>` — per-process RPC server-target queues, such as heat's
  `heat-engine-listener.<engine_id>`.

It does not match:

- Notification queues such as `versioned_notifications.info` — these are
  durable and may hold buffered messages without a consumer, so they must not
  be deleted.
- Service queues with stable names such as `scheduler.nova-scheduler-1` — these
  are bounded and reused across restarts.

Choose `expires` well above normal consumer reconnect windows so a queue that
is briefly without a consumer is not deleted during a routine reconnect. For
reference, `oslo.messaging`'s own `rabbit_transient_queues_ttl` defaults to
`1800000` ms; the example above uses one hour.

Use a narrower or wider pattern if your deployment needs it. For example:

```yaml
spec:
  pattern: '^(reply_.*|.*_fanout_.*)$'
```

### Notes

- An `x-expires` queue argument set by the client (as `oslo.messaging` does for
  reply and fanout queues) wins over a policy. The policy mainly takes effect
  on the RPC server-target queues that have no other expiry.
- On the service side, enabling `use_queue_manager=true` where it is supported
  reduces fanout and reply queue churn by giving those queues deterministic
  names. It does not change the UUID-keyed server-target queues, which is why
  the expiry policy is still needed.
- This policy is only useful on Quorum clusters. On a Mirrored cluster the
  transient queues are classic queues and RabbitMQ already deletes them when
  their consumer disconnects.

## Expiring messages and deleting unused queues

Add `message-ttl` to the definition to drop messages older than the configured
age, in milliseconds. Messages are dead-lettered if a dead-letter exchange is
configured, and discarded otherwise.

Add `expires` to delete a queue after it has been unused for the configured
time, in milliseconds. This does not assume an OpenStack queue naming scheme.

Both keys work on any queue type. Either one can be used alone. When both apply
to the same queues, put them in one resource: two policies that match the same
queue compete, and only one of them takes effect.

```yaml
apiVersion: rabbitmq.openstack.org/v1beta1
kind: RabbitMQPolicy
metadata:
  name: clear-queue-policies
spec:
  rabbitmqClusterName: rabbitmq
  pattern: "^clear-.*"
  applyTo: queues
  definition:
    message-ttl: 60000
    expires: 1800000
```

## Removing a policy

Delete the `RabbitMQPolicy` resource. The finalizer removes the policy from the
broker before the resource goes away, as long as the `RabbitMq` cluster still
exists. If the cluster is being deleted or is already gone, the finalizer is
removed without contacting the broker and the policy may remain in the broker
definitions.
