-- ARGV[1]: the revision. Returns head, oldest, the schema revision in effect
-- and its text.
local rev = tonumber(ARGV[1])
local h, o = head(), oldest()
local s = schemaAt(rev)
local text = ''
if s > 0 then text = redis.call('HGET', P .. 'schematext', s) or '' end
return {tostring(h), tostring(o), tostring(s), text}
