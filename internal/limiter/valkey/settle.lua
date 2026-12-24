-- Corrects an earlier charge in one atomic step: limiter.SettleTAT in Lua.
-- KEYS[1] = bucket key
-- ARGV[1] = how far to move the TAT (µs; negative = refund),
-- ARGV[2] = the largest debt (µs)
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])

local tat = tonumber(redis.call('GET', KEYS[1]) or 0)
local new = math.min(math.max(tat, now) + tonumber(ARGV[1]), now + tonumber(ARGV[2]))
if new > now then
  redis.call('SET', KEYS[1], new, 'PX', math.ceil((new - now) / 1000))
elseif tat > now then
  -- Full again. Letting it expire needs no permission for DEL.
  redis.call('SET', KEYS[1], now, 'PX', 1)
end
return {}
