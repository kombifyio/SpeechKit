package io.kombify.speechkit.coinstall.v1;

parcelable ProvisionRequest {
    String deviceId;
    // Additive on v1: the SHA-256 hex of a bearer the Gateway refused (401),
    // computed with CoinstallContract.bearerDigest. Non-empty asks the callee to
    // renew instead of answering with the session it still holds; the digest is
    // sent rather than the bearer so no token travels back over the binder.
    // Null or empty is an ordinary provision: what an older caller always sends,
    // and what a newer callee reads from a caller that predates this field.
    String rejectedBearerDigest;
}
