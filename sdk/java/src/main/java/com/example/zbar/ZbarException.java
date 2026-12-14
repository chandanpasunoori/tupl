package com.example.zbar;

/** An error from the server, or from the call. It never holds the API key. */
public final class ZbarException extends RuntimeException {
    private static final long serialVersionUID = 1L;

    private final Code code;
    private final String reason;
    private final String requestId;

    ZbarException(Code code, String message, String reason, String requestId) {
        super("zbar: " + code + ": " + message + (requestId.isEmpty() ? "" : " (request " + requestId + ")"));
        this.code = code;
        this.reason = reason;
        this.requestId = requestId;
    }

    ZbarException(Code code, String message) {
        this(code, message, "", "");
    }

    static ZbarException invalid(String message) {
        return new ZbarException(Code.INVALID_ARGUMENT, message, "invalid", "");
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
