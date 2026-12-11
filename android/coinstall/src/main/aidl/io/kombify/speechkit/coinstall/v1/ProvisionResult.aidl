package io.kombify.speechkit.coinstall.v1;

parcelable ProvisionResult {
    String serverUrl;
    String bearerToken;
    String subject;
    // Milliseconds since epoch. Zero means the callee did not pin an expiry;
    // the caller may use a local TTL. Additive on v1: unread by older callers.
    long expiresAtEpochMs;
    // Additive on v1: how a ProvisionRequest.rejectedBearerDigest was answered,
    // one of CoinstallContract.RENEWAL_*. Zero when no renewal was asked and on
    // every callee that predates the field. RENEWAL_UNAVAILABLE leaves the
    // bearer fields empty and means retry later, never "sign in".
    int renewalOutcome;
}
