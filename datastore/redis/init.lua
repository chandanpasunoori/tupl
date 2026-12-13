-- ARGV[1]: a new random id, kept only if the store has none.
redis.call('SETNX', P .. 'id', ARGV[1])
redis.call('SETNX', P .. 'head', 0)
redis.call('SETNX', P .. 'oldest', 0)
return redis.call('GET', P .. 'id')
