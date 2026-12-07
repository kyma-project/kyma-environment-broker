<!--{"metadata":{"publish":false}}-->

# Actions Recording

Kyma Environment Broker (KEB) records actions as part of its audit logging and operational observability. These actions include subaccount movements and service plan updates, which are essential for tracking changes to Kyma runtimes over time.

## Overview

Actions are stored in persistent storage and are not deleted even when a runtime instance is deprovisioned. This enables historical tracking and auditing of important lifecycle events. Audit logs can be retrieved from the `/runtimes` endpoint by setting the `actions` query parameter to `true`. They are accessible through the KCP CLI and include metadata such as instance ID, timestamps, messages, action types, and old/new values.

## Supported Action Types

|          Action Type          | Description                                                                                                              |
|-----------------------------|--------------------------------------------------------------------------------------------------------------------------|
|      `SubaccountMovement`     | Represents the reassignment of a Kyma runtime to a different global account. See [Subaccount Movement](03-75-subaccount-movement.md). |
|          `PlanUpdate`         | Indicates a change in the service plan for a Kyma runtime. See [Service Plan Updates](03-83-plan-updates.md).                          |
| `SMCredentialsUpdate`         | Records a change to the SAP Service Manager operator credentials (`sm_operator_credentials`) for a Kyma runtime. The message lists the credential fields that changed; `oldValue` and `newValue` are not used. |
| `BTPSecretSync`               | Records the outcome of reconciling the `sap-btp-manager` Secret in the Kyma cluster during an update operation. Recorded for each write or deliberate skip of a user-managed Secret, but not for the no-op "already up to date" outcome; `oldValue` and `newValue` are not used. See [SAP Service Manager Credentials Synchronization](03-91-btp-operator-credentials-sync.md). |

## Examples

Actions for an instance are returned by the `/runtimes` endpoint with the `actions=true` query parameter. Each action includes an action `ID`, `type`, `instanceID`, `message`, optional `oldValue`/`newValue`, and a `createdAt` timestamp.

A plan upgrade records the old and new plan IDs in `oldValue`/`newValue`:

```json
{
  "type": "plan_update",
  "instanceID": "a1b2c3d4-0000-1111-2222-333344445555",
  "message": "Plan updated from aws (PlanID: 361c511f-f939-4621-b228-d0fb79a1fe15) to build-runtime-aws (PlanID: 6aae0ff3-89f7-4f12-86de-51466145422e).",
  "oldValue": "361c511f-f939-4621-b228-d0fb79a1fe15",
  "newValue": "6aae0ff3-89f7-4f12-86de-51466145422e",
  "createdAt": "2026-12-03T10:15:00Z"
}
```

A subaccount movement records the previous and new global account IDs:

```json
{
  "type": "subaccount_movement",
  "instanceID": "a1b2c3d4-0000-1111-2222-333344445555",
  "message": "Subaccount sub-id moved from Global Account 11111111-1111-1111-1111-111111111111 to 22222222-2222-2222-2222-222222222222.",
  "oldValue": "11111111-1111-1111-1111-111111111111",
  "newValue": "22222222-2222-2222-2222-222222222222",
  "createdAt": "2026-12-03T10:16:00Z"
}
```

A Service Manager credentials change lists the changed fields in the message and leaves `oldValue`/`newValue` empty (the credential values are never recorded):

```json
{
  "type": "sm_credentials_update",
  "instanceID": "a1b2c3d4-0000-1111-2222-333344445555",
  "message": "Service Manager credentials updated for instance a1b2c3d4-0000-1111-2222-333344445555. Fields changed: [ClientSecret]",
  "oldValue": "",
  "newValue": "",
  "createdAt": "2026-12-03T10:17:00Z"
}
```

A `btp_secret_sync` action records what happened to the `sap-btp-manager` Secret in the Kyma cluster:

```json
{
  "type": "btp_secret_sync",
  "instanceID": "a1b2c3d4-0000-1111-2222-333344445555",
  "message": "sap-btp-manager Secret updated with new credentials",
  "oldValue": "",
  "newValue": "",
  "createdAt": "2026-12-03T10:17:01Z"
}
```

## BTP Secret Synchronization Messages

The `message` of a `btp_secret_sync` action identifies which outcome the synchronization step applied to the `sap-btp-manager` Secret. The possible messages are the following. 

> ### Note:
> Here, *stable fields* are the Secret's `clientid` and `tokenurl`, which do not change when only `clientsecret` is rotated. For details, see [SAP Service Manager Credentials Synchronization](03-91-btp-operator-credentials-sync.md).

| Message | Outcome |
|---------|---------|
| `sap-btp-manager Secret updated with new credentials` | The Secret was absent or its data differed from the credentials, so it was created or overwritten. |
| `sap-btp-manager Secret updated with new credentials, skip-reconciliation label removed` | The Secret carried the `kyma-project.io/skip-reconciliation` label, its stable fields and `cluster_id` matched the credentials (a rotation), so the credentials were overwritten and the label was removed. |
| `sap-btp-manager Secret credentials updated, cluster ID and skip-reconciliation label preserved` | The Secret carried the label and its stable fields matched, but its `cluster_id` differed; the credentials were rotated while the existing `cluster_id` and the label were kept. |
| `sap-btp-manager Secret not updated: skip-reconciliation label present and stable fields differ — user manages this secret` | The Secret carried the label and its stable fields differed, so it is user-managed and was left untouched. |

No `btp_secret_sync` action is recorded for the two outcomes where nothing changes in the SKR cluster: when the Secret is already up to date, and when the instance was provisioned without SM credentials (no `cluster_id`), so the synchronization step skips. See [SAP Service Manager Credentials Synchronization](03-91-btp-operator-credentials-sync.md).
