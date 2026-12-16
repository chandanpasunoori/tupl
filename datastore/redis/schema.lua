-- ARGV[1]: {text, ifs, pre, ifh}, ifh the head the write expects or 0 for
-- any; ARGV[2]: test clock or ''.
local req = cjson.decode(ARGV[1])
local h = head()
local cur = schemaAt(h)
if cur ~= req.ifs then return {'schema', tostring(cur)} end
if req.ifh ~= 0 and req.ifh ~= h then return {'head', tostring(h)} end
local failed = checkConditions(req.pre, '0', nil, tonumber(req.now))
if failed then return failed end
local rev = h + 1
redis.call('ZADD', P .. 'schemas', rev, rev)
redis.call('HSET', P .. 'schematext', rev, req.text)
commit(rev, {}, {}, req.text, ARGV[2])
return {'ok', tostring(rev)}
