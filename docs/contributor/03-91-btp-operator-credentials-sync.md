<!--{"metadata":{"publish":true}}-->

# SAP Service Manager Credentials Synchronization

During an update operation, Kyma Environment Broker (KEB) updates the `sap-btp-manager` Secret in a Kyma runtime cluster to match the SAP Service Manager operator credentials passed from the SAP BTP cockpit. This document describes when the update runs, how KEB decides whether to write the Secret, and how it handles the `kyma-project.io/skip-reconciliation` label.

## Overview

KEB writes the `sap-btp-manager` Secret in the `kyma-system` namespace of the Kyma cluster. BTP Manager reads this Secret and propagates the credentials into the `sap-btp-service-operator` Secret, from which the SAP BTP service operator reads them. The credentials originate as `sm_operator_credentials` in the ERS context of a provisioning or update request and are stored (encrypted) in the KEB database.

Whenever the credentials change, the Secret in the Kyma cluster must be updated to reflect the changes. KEB keeps the Secret synchronized in the following independent ways:

* **At update time** - the `Sync_BTP_Operator_Credentials` step of the update operation, described in this document. It reacts immediately to a credentials change in an update request.
* **Periodically** - the Runtime Reconciler Job, which runs on a configurable interval (set to 24 hours) and restores the Secret to match the credentials stored in the KEB database if it has been changed or deleted in the Kyma cluster. See [Runtime Reconciler](07-10-runtime-reconciler.md).

The Secret stores five keys: `clientid`, `clientsecret`, `sm_url`, `tokenurl` (populated from the `url` credential field), and `cluster_id`. KEB generates the `cluster_id`, which is stable for the lifetime of the instance. `xsappname` is part of the credentials in the database but is not written to the Secret.

## When the Synchronization Runs

The synchronization runs as part of the `Sync_BTP_Operator_Credentials` step in the `btp-operator` stage of the update operation. It runs only when the update request carries `sm_operator_credentials` in its context, gated by the `WhenSMOperatorCredentialsProvided` condition.

Because the presence of `sm_operator_credentials` in the context marks the request as a real update (see [Updating Kyma Runtime on SAP Platform](../user/03-25-runtime-updates.md)), a credentials-only `PATCH` still creates an asynchronous update operation (HTTP `202`), even when no `parameters` change and even when the submitted credentials are identical to those already stored. This is deliberate: matching stored credentials does not guarantee that the Secret in the Kyma cluster is in sync, because an earlier synchronization might have skipped the Secret (for example, due to the `kyma-project.io/skip-reconciliation` label) or failed to write it. The step then reconciles the Secret in the Kyma cluster.

## Synchronization Logic

The step reads the `sap-btp-manager` Secret from the Kyma cluster and reconciles it against the credentials carried by the operation. The following table applies to a Secret that does not have the `kyma-project.io/skip-reconciliation` label. A labeled Secret is handled by the [skip-reconciliation logic](#the-kyma-projectioskip-reconciliation-label) instead.

| Condition | Action | Rationale |
|-----------|--------|-----------|
| Secret present, but its data differs from the credentials | The Secret is updated with the credentials. | This is the credential-rotation case: the credentials are written to the Kyma cluster. |
| Secret absent in the Kyma cluster | The Secret (and the `kyma-system` namespace, if needed) is created. | The Kyma cluster has no Secret yet, so KEB creates it from the credentials. |
| Secret present and already equal to the credentials | No write. | The Secret already holds the credentials; writing would be a no-op. |
| Request provides only some credential fields (partial update) | Only the provided fields are written; the other fields keep their stored values. | Supports partial credential rotation, where typically only `clientsecret` changes. |

Transient errors (runtime client unavailable, failed read or write) cause the step to retry rather than fail immediately. The step retries for a bounded period, after which the operation either succeeds or fails.

## The `kyma-project.io/skip-reconciliation` Label

An operator can set the `kyma-project.io/skip-reconciliation: "true"` label on the `sap-btp-manager` Secret to tell KEB to skip automatic management of the Secret. KEB interprets the label by comparing the Secret's stable fields (`clientid` and `tokenurl` - these do not change when only a service binding's `clientsecret` is rotated) and its `cluster_id` against the incoming credentials.

When the Secret carries the label, the step follows one of the following scenarios:

| Condition | Action | Rationale |
|-----------|--------|-----------|
| Stable fields match **and** `cluster_id` matches | Remove the label and write the credentials. | The label was set only to protect the Secret during a credential rotation. The rotation is now applied, so automatic reconciliation can resume. |
| Stable fields match **but** `cluster_id` differs | Update the credentials, but keep the existing `cluster_id` and keep the label. | An out-of-band `cluster_id` is unexpected. The credentials are still rotated, but the unexpected `cluster_id` and the protective label are left untouched for investigation. |
| Stable fields differ | Leave the Secret untouched. | A different `clientid` or `tokenurl` indicates the operator intentionally manages this Secret with credentials from a different SAP Service Manager instance. KEB must not overwrite it. |

> ### Note:
> The periodic Runtime Reconciler Job also honors the `kyma-project.io/skip-reconciliation` label and skips reconciliation for a labeled Secret. See [Runtime Reconciler](07-10-runtime-reconciler.md).

## Audit Actions

Two separate audit actions record the credential lifecycle, as described in the following table. Both store the details in the action message. Neither uses the `oldValue`/`newValue` fields (they are empty).

| Action | When it is recorded | What the message contains |
|--------|---------------------|---------------------------|
| `SMCredentialsUpdate` | Synchronously in the update endpoint, after the instance is persisted with changed `sm_operator_credentials`. | The names of the credential fields that changed (for example, `ClientSecret`). |
| `BTPSecretSync` | By the synchronization step, for each outcome that writes the Secret or deliberately skips a user-managed Secret. It is not recorded for the no-op "already up to date" outcome. | The outcome applied to the `sap-btp-manager` Secret in the Kyma cluster. |

With both actions recorded, the audit trail distinguishes "credentials changed in the KEB database" (`SMCredentialsUpdate`) from "Secret reconciled in the Kyma cluster" (`BTPSecretSync`). See [Actions Recording](03-90-actions-recording.md).
