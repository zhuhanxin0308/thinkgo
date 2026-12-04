package redis

const redisEpochReadBarrier = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
return redis.call("HGET", KEYS[1], "sequence")
`

const redisEpochCheckPermitForCompaction = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return -1 end
if redis.call("GET", KEYS[2]) == ARGV[1] then return 1 end
local field="permit:"..KEYS[2]
if redis.call("HEXISTS",KEYS[1],field)==0 then return 0 end
local count=tonumber(redis.call("HGET",KEYS[1],"permit-count"))
if not count or count<=0 then return -1 end
if redis.acl_check_cmd and
	(not redis.acl_check_cmd("HDEL",KEYS[1],field) or
	 not redis.acl_check_cmd("HINCRBY",KEYS[1],"permit-count",-1)) then
	return redis.error_reply("Redis epoch receipt cleanup ACL denied")
end
redis.call("HDEL", KEYS[1], field)
redis.call("HINCRBY",KEYS[1],"permit-count",-1)
return 0
`

const redisEpochRetireExact = redisEpochDecimalComparison + `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
local maxCharge=tonumber(ARGV[3])
local count=tonumber(redis.call("HGET",KEYS[1],"exact-count"))
local bytes=tonumber(redis.call("HGET",KEYS[1],"exact-bytes"))
if not count or not bytes or count<0 or bytes<0 then return 0 end
local seen={}
local retired={}
for i=2,#KEYS do
	local field="exact:"..ARGV[i+2]
	local old=redis.call("HGET",KEYS[1],field)
	if old and not seen[field] and not before(ARGV[2],old) and redis.call("EXISTS",KEYS[i]) == 0 then
		seen[field]=true
		retired[#retired+1]=field
		bytes=bytes-string.len(field)-maxCharge
		count=count-1
	end
end
if bytes<0 or count<0 then return 0 end
if #retired>0 then
	if redis.acl_check_cmd and
		(not redis.acl_check_cmd("HDEL",KEYS[1],unpack(retired)) or
		 not redis.acl_check_cmd("HSET",KEYS[1],"exact-count",count,"exact-bytes",bytes)) then
		return redis.error_reply("Redis epoch exact cleanup ACL denied")
	end
	redis.call("HDEL",KEYS[1],unpack(retired))
	redis.call("HSET",KEYS[1],"exact-count",count,"exact-bytes",bytes)
end
return 1
`
