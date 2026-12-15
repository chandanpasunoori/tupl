package io.github.chandanpasunoori.tupl;

import java.net.InetAddress;
import java.net.UnknownHostException;
import java.net.spi.InetAddressResolver;
import java.net.spi.InetAddressResolverProvider;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.stream.Stream;

/**
 * The tests' name resolver, through the JDK's resolver SPI: slow.tupl.test takes 0.8s, count.tupl.test counts its
 * lookups and refuses the first {@link #refuse} of them; both resolve to 127.0.0.1. Other names go to the JDK's own
 * resolver. DNS caching is off in the tests (tupl-test.security), so every connection looks its name up.
 */
public final class TestResolver extends InetAddressResolverProvider {
    static final AtomicInteger lookups = new AtomicInteger();
    static final AtomicInteger refuse = new AtomicInteger();

    @Override
    public InetAddressResolver get(Configuration configuration) {
        InetAddressResolver builtin = configuration.builtinResolver();
        return new InetAddressResolver() {
            @Override
            public Stream<InetAddress> lookupByName(String host, LookupPolicy policy) throws UnknownHostException {
                switch (host) {
                    case "slow.tupl.test" -> {
                        try {
                            Thread.sleep(800);
                        } catch (InterruptedException e) {
                            Thread.currentThread().interrupt();
                        }
                        return Stream.of(InetAddress.getByAddress(host, new byte[] {127, 0, 0, 1}));
                    }
                    case "count.tupl.test" -> {
                        lookups.incrementAndGet();
                        if (refuse.getAndUpdate(n -> Math.max(0, n - 1)) > 0) {
                            throw new UnknownHostException(host + ": refused by the test");
                        }
                        return Stream.of(InetAddress.getByAddress(host, new byte[] {127, 0, 0, 1}));
                    }
                    default -> {
                        return builtin.lookupByName(host, policy);
                    }
                }
            }

            @Override
            public String lookupByAddress(byte[] addr) throws UnknownHostException {
                return builtin.lookupByAddress(addr);
            }
        };
    }

    @Override
    public String name() {
        return "tupl-test";
    }
}
