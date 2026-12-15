package io.github.chandanpasunoori.tupl;

/** An error from the server, or from the call. It never holds the API key. */
public final class TuplException extends RuntimeException {
    private static final long serialVersionUID = 1L;

    private final Code code;
    private final String reason;
    private final String requestId;

    TuplException(Code code, String message, String reason, String requestId) {
        super("tupl: " + code + ": " + message + (requestId.isEmpty() ? "" : " (request " + requestId + ")"));
        this.code = code;
        this.reason = reason;
        this.requestId = requestId;
    }

    TuplException(Code code, String message) {
        this(code, message, "", "");
    }

    static TuplException invalid(String message) {
        return new TuplException(Code.INVALID_ARGUMENT, message, "invalid", "");
    }

    /** The server's code. */
    public Code code() {
        return code;
    }

    /** Which error it is when a code covers several: precondition, no_schema, orphans, ... */
    public String reason() {
        return reason;
    }

    /** The id that ties the error to the server's log, if the server gave one. */
    public String requestId() {
        return requestId;
    }
}
