-- One batch of a read: ARGV[1] the filter, ARGV[2] the revision, ARGV[3] the
-- key to start after, ARGV[4] the most to return, ARGV[5] the most keys to
-- look at. Returns head, oldest, whether the range ended, the last key
-- looked at, then the keys visible at the revision, each with its expiration
-- after a tab when it has one. The range check and the rows come from one
-- atomic script.
local f = cjson.decode(ARGV[1])
local rev, n, budget = tonumber(ARGV[2]), tonumber(ARGV[4]), tonumber(ARGV[5])
local h, o = head(), oldest()
local out = {tostring(h), tostring(o)}
if rev > h or rev < o then return out end
local found = {}
local k = exactKey(f)
local last, ended
if k then
  local v = k > ARGV[3] and visibleAt(versions(k), rev)
  if v then found[1] = entry(k, v[3], v[4]) end
  last, ended = k, true
else
  last, ended = scan(f, ARGV[3], budget, function(key)
    if matches(f, key) then
      local v = visibleAt(versions(key), rev)
      if v then found[#found + 1] = entry(key, v[3], v[4]) end
    end
    return #found >= n
  end)
end
if #found >= n then ended = false end
out[3] = ended and '1' or '0'
out[4] = last
for _, key in ipairs(found) do out[#out + 1] = key end
return out
