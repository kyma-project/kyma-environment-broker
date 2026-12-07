<!--{"metadata":{"publish":true}}-->

# Automatic Rotation of Service Manager Operator Credentials

SAP BTP, Kyma runtime uses SAP Service Manager (SM) operator credentials so that the SAP BTP service operator in the cluster can call Service Manager. These credentials are rotated automatically on a recurring schedule. The rotation is triggered by SAP Cloud Management service (CIS); you do not need to take any action, and there is no downtime.

## What Happens from Your Perspective

Rotation is transparent:

* You do not trigger or schedule it. CIS drives the rotation.
* Your cluster keeps working throughout. The previous credentials stay valid until the cluster uses the new ones, so there is no interruption.
* After a rotation, the `sap-btp-manager` Secret in the `kyma-system` namespace holds the new credentials. In practice only the `clientsecret` changes; `clientid`, `url`, and `sm_url` stay the same.

You can confirm a rotation happened from the instance audit log (the `/runtimes` endpoint with `actions=true`): an `SMCredentialsUpdate` action records that the credentials changed, and a `BTPSecretSync` action records that the `sap-btp-manager` Secret was updated in the cluster. See [Actions Recording](../contributor/03-90-actions-recording.md).

## How a Rotation Proceeds

1. CIS creates a new Service Manager binding (new `clientsecret`) and sends the new credentials to Kyma Environment Broker (KEB).
2. KEB writes them to the `sap-btp-manager` Secret, and the SAP BTP service operator starts using them.
3. Only after the cluster uses the new credentials does CIS delete the old binding. This overlap is what keeps the rotation downtime-free.

## The `kyma-project.io/skip-reconciliation` Label

KEB normally keeps the `sap-btp-manager` Secret synchronized with the credentials it stores, and reverts manual changes. With the `kyma-project.io/skip-reconciliation: "true"` label, KEB does not reconcile the Secret. The label has the following effects:

* **During rotation**, KEB recognizes the incoming credentials as the same Service Manager instance (the `clientid` and token URL match), writes the new `clientsecret`, and removes the label so normal reconciliation resumes.
* **If you manage the Secret yourself** and point it at a different Service Manager instance (the `clientid` or token URL differ), KEB leaves both the Secret and the label untouched.

For the full behavior, see [SAP Service Manager Credentials Synchronization](../contributor/03-91-btp-operator-credentials-sync.md).
