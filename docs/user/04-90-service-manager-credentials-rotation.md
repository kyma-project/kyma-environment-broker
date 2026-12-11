<!--{"metadata":{"publish":true}}-->

  # Automatic Rotation of SAP Service Manager Operator Credentials                                                                                                                                                                                
   
 Kyma runtime on SAP platform automatically rotates SAP Service Manager operator credentials on a recurring schedule. You do not need to take any action, and there is no downtime.                                                                     
                  
  ## What to Expect                                                                                                                                                                                                                               
                  
  The rotation of the SAP Service Manager operator credentials is transparent. As a cluster user, you observe the following:

  * SAP Cloud Management service drives the rotation. You do not trigger or schedule it.                                                                                                                                                          
  * Your cluster keeps working throughout. The previous credentials stay valid until the cluster uses the new ones, so there is no interruption.
                                                                                                                                                                                                                                                  
  After the rotation, the `sap-btp-manager` Secret in the `kyma-system` namespace holds the new credentials. The `clientsecret` changes, but `clientid`, `tokenurl`, and `sm_url` stay the same.                                                  
                                                                                                                                                                                                                                                  
  ## Rotation Process                                                                                                                                                                                                                             
                  
  SAP Cloud Management service creates a new SAP Service Manager binding (new `clientsecret`) and sends the new credentials to your Kyma runtime. The `sap-btp-manager` Secret is then updated with the new credentials, and the SAP BTP service  
  operator starts using them. Only after the cluster uses the new credentials does SAP Cloud Management service delete the old binding. This overlap keeps the rotation downtime-free.
                                                                                                                                                                                                                                                  
  ## Verifying a Rotation                                                                                                                                                                                                                         
   
  If you want to confirm a rotation happened, you can check the instance audit log, retrieved from the `/runtimes` endpoint with `actions=true`. Two actions record the rotation: an `SMCredentialsUpdate` action records that the credentials    
  changed in the database, and a `BTPSecretSync` action records that the `sap-btp-manager` Secret was updated in the cluster. Each action stores the details in its message.
                                                                                                                                                                                                                                                  
  ## Rotation Behavior When Reconciliation Is Paused

  Kyma runtime keeps the `sap-btp-manager` Secret synchronized with the credentials it stores and reverts manual changes. If you have set the `kyma-project.io/skip-reconciliation: "true"` label to manage the `sap-btp-manager` Secret 
  manually, the rotation behavior depends on whether the incoming credentials belong to the same Service Manager instance.
                                                                                                                                                                                                                                                  
  * If the incoming credentials belong to the same SAP Service Manager instance (the `clientid` and `tokenurl` match), your Kyma runtime recognizes them, writes the new `clientsecret`, and removes the label so normal reconciliation resumes.  
  * If you manage the Secret yourself and point it at a different SAP Service Manager instance (the `clientid` and `tokenurl` don't match), both the Secret and the label remain untouched.
