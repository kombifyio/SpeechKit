package io.kombify.speechkit.net

/**
 * The user-facing reason class SpeechKit puts on every voice error frame and
 * classed HTTP error body (`class`, Go `cascaded.ErrorClass`). A surface renders
 * its localized text from the class, never from the server's English message:
 * a used-up limit never reads like a missing right, an outage never like a denial.
 */
enum class VoiceErrorClass(val wire: String) {
    /** A usage limit of the account or device is reached (credit, rate, conversations per device). */
    LIMIT("limit"),

    /** The service or a provider could not answer; trying again later helps. */
    OUTAGE("outage"),

    /** The account, plan or agent lacks the right. */
    RIGHT("right"),

    /** Cloud voice or recording consent is missing. */
    CONSENT("consent"),

    /** The session's authorization ran out; start a new session. */
    EXPIRED("expired"),
    ;

    /**
     * The class a person is shown. An authorization that ran out is renewed in
     * the background and is never the person's to fix, so it reads as a
     * passing outage with a retry, never as a sign-in or session error.
     */
    fun shown(): VoiceErrorClass = if (this == EXPIRED) OUTAGE else this

    companion object {
        /** The class a server named, or null when it named none or an unknown one. */
        fun fromWire(value: String?): VoiceErrorClass? = entries.firstOrNull { it.wire == value }

        private val AUTHORIZATION_CODES = setOf(
            "auth_expired", "authorization_expired", "auth_required", "unauthorized",
            "token_expired", "authentication_failed",
        )

        /**
         * The class of a failure that arrived without one: an authorization code
         * is renewed in the background and reads as a passing outage.
         */
        fun forCode(code: String?): VoiceErrorClass? = if (code in AUTHORIZATION_CODES) OUTAGE else null
    }
}
