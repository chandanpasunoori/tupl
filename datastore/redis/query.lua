-- One batch of a read: ARGV[1] the filter, ARGV[2] the revision, ARGV[3] the
-- key to start after, ARGV[4] the most to return, ARGV[5] the most keys to
-- look at. Returns head, oldest, whether the range ended, the last key
-- looked at, then the keys visible at the revision. The range check and the
-- rows come from one atomic script.
local f = cjson.decode(ARGV[1])
local rev, n, budget = tonumber(ARGV[2]), tonumber(ARGV[4]), tonumber(ARGV[5])
local h, o = head(), oldest()
local out = {tostring(h), tostring(o)}
if rev > h or rev < o then return out end
local found = {}
local k = exactKey(f)
local last, ended
if k then
  if k > ARGV[3] and visible(versions(k), rev) then found[1] = k end
  last, ended = k, true
else
  last, ended = scan(f, ARGV[3], budget, function(key)
    if matches(f, key) and visible(versions(key), rev) then found[#found + 1] = key end
    return #found >= n
  end)
end
if #found >= n then ended = false end
out[3] = ended and '1' or '0'
out[4] = last
for _, key in ipairs(found) do out[#out + 1] = key end
return out
