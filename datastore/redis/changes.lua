-- ARGV[1]: the revision to read after, ARGV[2]: how many. Returns head,
-- oldest, then the stream entries. Checking the range and reading the stream
-- in one script means compaction can't trim entries in between.
local after = tonumber(ARGV[1])
local h, o = head(), oldest()
if after < o or after > h then return {tostring(h), tostring(o)} end
local entries = redis.call('XRANGE', P .. 'changes', string.format('%d-2', after), '+', 'COUNT', tonumber(ARGV[2]))
return {tostring(h), tostring(o), entries}
