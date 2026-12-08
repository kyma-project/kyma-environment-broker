<!--{"metadata":{"publish":true}}-->

# Automatic Rotation of SAP Service Manager Operator Credentials

Kyma runtime on SAP platform uses SAP Service Manager operator credentials so that the SAP BTP service operator in the cluster can call Service Manager. These credentials are rotated automatically on a recurring schedule. You do not need to take any action, and there is no downtime.

## What to Expect

The rotation is transparent. As a cluster user, you observe the following:

*  SAP Cloud Management service drives the rotation. You do not trigger or schedule it.
* Your cluster keeps working throughout. The previous credentials stay valid until the cluster uses the new ones, so there is no interruption.
* After the rotation, the `sap-btp-manager` Secret in the `kyma-system` namespace holds the new credentials. In practice, only the `clientsecret` changes, but `clientid`, `url`, and `sm_url` stay the same.

You can confirm a rotation happened from the instance audit log, retrieved from the `/runtimes` endpoint with `actions=true`. Two actions record the rotation: an `SMCredentialsUpdate` action records that the credentials changed in the database, and a `BTPSecretSync` action records that the `sap-btp-manager` Secret was updated in the cluster. Each action stores the details in its message; the `oldValue` and `newValue` fields are not used.

## The Rotation Process

1. SAP Cloud Management service creates a new Service Manager binding (new `clientsecret`) and sends the new credentials to your Kyma runtime.
2. The sap-btp-manager Secret is updated with the new credentials, and the SAP BTP service operator starts using them.
3. Only after the cluster uses the new credentials does SAP Cloud Management service delete the old binding. This overlap is what keeps the rotation downtime-free.

## The `kyma-project.io/skip-reconciliation` Label

Kyma runtime keeps the `sap-btp-manager` Secret synchronized with the credentials it stores and reverts manual changes. With the `kyma-project.io/skip-reconciliation: "true"` label, Kyma runtime does not reconcile the Secret. The label has the following effects:

* During rotation, your Kyma runtime recognizes the incoming credentials as belonging to the same Service Manager instance (the `clientid` and token URL match), writes the new `clientsecret`, and removes the label so normal reconciliation resumes.
* If you manage the Secret yourself and point it at a different Service Manager instance (the `clientid` and token URL don't match), both the Secret and the label remain untouched.
