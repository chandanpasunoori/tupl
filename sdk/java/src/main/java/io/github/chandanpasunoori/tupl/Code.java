package io.github.chandanpasunoori.tupl;

import java.util.Locale;

/** The kind of an error, as the server reports it. {@link #toString} is its wire name, such as {@code failed_precondition}. */
public enum Code {
    CANCELED,
    UNKNOWN,
    INVALID_ARGUMENT,
    DEADLINE_EXCEEDED,
    NOT_FOUND,
    ALREADY_EXISTS,
    PERMISSION_DENIED,
    RESOURCE_EXHAUSTED,
    FAILED_PRECONDITION,
    ABORTED,
    OUT_OF_RANGE,
    UNIMPLEMENTED,
    INTERNAL,
    UNAVAILABLE,
    DATA_LOSS,
    UNAUTHENTICATED;

    /** The code with this wire name; a name no client knows is {@link #UNKNOWN}. */
    public static Code fromName(String name) {
        for (Code c : values()) {
            if (c.toString().equals(name)) {
                return c;
            }
        }
        return UNKNOWN;
    }

    static boolean known(String name) {
        for (Code c : values()) {
            if (c.toString().equals(name)) {
                return true;
            }
        }
        return false;
    }

    @Override
    public String toString() {
        return name().toLowerCase(Locale.ROOT);
    }
}
