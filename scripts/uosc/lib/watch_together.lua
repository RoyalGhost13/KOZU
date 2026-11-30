--[[ Watch-Together. Owns menu construction, local session state,
-- mpv property observers, and one-shot worker invocations. The worker
-- (tools/kozu-watch-together) owns rooms, heartbeats, host authority, and
-- drift decisions; this file only reports local state and applies the
-- allowlisted actions the worker returns (pause, seek, speed nudge, notify).
-- Remote data can never load files, run commands, or touch the playlist.
-- The host may explicitly share its file (streamed over http, or a
-- link it already plays). A stream offer opens on an explicit Accept click,
-- or by itself with auto_accept_stream=yes (opt-in, trusted circles only).
-- Default is disconnected: no worker call and no network until Host/Join. ]]

watch_options = {
	worker = '', room = '', endpoint = '', tls_insecure = 'no',
	drift_tolerance = 1.5, report_interval = 2, reconnect = 'yes',
	on_mismatch = 'warn', follow_match = 'no', auto_accept_stream = 'no',
	stream_bind = '127.0.0.1:8999', stream_advertise = '',
}
opt.read_options(watch_options, 'kozu-watch-together')
watch_options.drift_tolerance = math.min(30, math.max(0.2, tonumber(watch_options.drift_tolerance) or 1.5))
watch_options.report_interval = math.min(30, math.max(1, tonumber(watch_options.report_interval) or 2))
if watch_options.on_mismatch ~= 'reject' then watch_options.on_mismatch = 'warn' end
if watch_options.follow_match ~= 'yes' then watch_options.follow_match = 'no' end
if watch_options.auto_accept_stream ~= 'yes' then watch_options.auto_accept_stream = 'no' end

watch = {
	connected = false, role = nil, room = nil, status = 'idle', match = true,
	parts = {}, id = nil, hold = false, seq = 0, secret = nil,
	pending_abort = nil, applying_remote = false, timer = nil, menu = nil,
	last_seek_target = nil, last_seek_at = 0, nudge_token = 0,
	announced = nil, relay_note = '', last_pos = nil,
	media_id = nil, offer = nil, sharing = false, adopted = nil,
	serve_abort = nil, pending_share = nil,
}

math.randomseed(os.time() + (tonumber(mp.get_property_native('pid')) or 0))

function watch_new_id()
	local hex = {}
	for _ = 1, 16 do hex[#hex + 1] = string.format('%x', math.random(0, 15)) end
	return table.concat(hex)
end
watch.id = watch_new_id()

function watch_new_room()
	local alpha = 'ABCDEFGHJKMNPQRSTUVWXYZ23456789'
	local out = {}
	for _ = 1, 6 do
		local i = math.random(1, #alpha)
		out[#out + 1] = alpha:sub(i, i)
	end
	return table.concat(out)
end

function watch_valid_room(room)
	return type(room) == 'string' and #room >= 3 and #room <= 32
		and room:match('^[A-Za-z0-9][A-Za-z0-9%-]*$') ~= nil
end

function watch_discover_worker()
	if watch_options.worker ~= '' then return watch_options.worker end
	for _, rel in ipairs({'tools/kozu-watch-together.exe', 'tools/kozu-watch-together/kozu-watch-together.exe'}) do
		local expanded = mp.command_native({'expand-path', '~~/' .. rel})
		if expanded and utils.file_info(expanded) then return expanded end
	end
	return 'kozu-watch-together'
end

function watch_worker_available()
	local worker = watch_discover_worker()
	if worker ~= 'kozu-watch-together' then return utils.file_info(worker) ~= nil end
	local probed = mp.command_native({
		name = 'subprocess', args = {worker, 'status', '--room', 'probe'},
		capture_stdout = true, capture_stderr = true, playback_only = false,
	})
	if not probed or probed.status ~= 0 then return false end
	return utils.parse_json(probed.stdout or '') ~= nil
end

function watch_endpoint_label()
	return watch_options.endpoint ~= '' and watch_options.endpoint or t('local only, no network')
end

function watch_collect()
	local path = mp.get_property_native('path')
	if not path then return nil end
	local raw_pos = mp.get_property_native('time-pos')
	if raw_pos == nil then return nil end
	local st = {
		is_url = is_protocol(path), path = path, size = 0, mtime = 0, url = '',
		paused = mp.get_property_native('pause') == true,
		pos = raw_pos,
		speed = mp.get_property_native('speed') or 1,
		duration = mp.get_property_native('duration') or 0,
		buffering = mp.get_property_native('paused-for-cache') == true,
		eof = mp.get_property_native('eof-reached') == true,
	}
	if st.is_url then
		st.url = path
		st.path = ''
	else
		local info = utils.file_info(path)
		if info then
			st.size = info.size or 0
			st.mtime = info.mtime or 0
		end
	end
	return st
end

function watch_add_relay_args(args)
	if watch_options.endpoint ~= '' then
		args[#args + 1] = '--endpoint'
		args[#args + 1] = watch_options.endpoint
		if watch_options.tls_insecure == 'yes' then args[#args + 1] = '--tls-insecure' end
		-- Secret lives in memory only: prompted at Host/Join, never in conf or logs.
		if watch.secret then
			args[#args + 1] = '--secret'
			args[#args + 1] = watch.secret
		end
	end
end

function watch_base_args(cmd, room, st)
	local args = {
		watch_discover_worker(), cmd, '--room', room,
		'--id', watch.id, '--drift-tol', tostring(watch_options.drift_tolerance),
	}
	watch_add_relay_args(args)
	if watch.sharing and watch.offer then
		args[#args + 1] = '--stream-url'
		args[#args + 1] = watch.offer.url
		args[#args + 1] = '--stream-id'
		args[#args + 1] = watch.offer.id
	end
	if st then
		if watch.adopted and st.is_url and st.url == watch.adopted.url then
			-- Accepted host stream: report the advertised identity so the
			-- room counts us in sync. Set only by the explicit Accept click.
			args[#args + 1] = '--media-id'
			args[#args + 1] = watch.adopted.id
		elseif st.is_url then
			args[#args + 1] = '--is-url'
			args[#args + 1] = '--url'
			args[#args + 1] = st.url
		else
			args[#args + 1] = '--path'
			args[#args + 1] = st.path
			args[#args + 1] = '--size'
			args[#args + 1] = tostring(st.size)
			args[#args + 1] = '--mtime'
			args[#args + 1] = tostring(st.mtime)
		end
		if st.paused then args[#args + 1] = '--paused' end
		args[#args + 1] = '--pos'
		args[#args + 1] = tostring(st.pos)
		args[#args + 1] = '--speed'
		args[#args + 1] = tostring(st.speed)
		args[#args + 1] = '--duration'
		args[#args + 1] = tostring(st.duration)
		if st.buffering then args[#args + 1] = '--buffering' end
		if st.eof then args[#args + 1] = '--eof' end
	end
	return args
end

function watch_announce(key, text, ms)
	if watch.announced == key then return end
	watch.announced = key
	if text then mp.commandv('show-text', text, ms or 3000) end
end

function watch_apply_action(a)
	if not a or a.type == 'none' then return end
	if a.type == 'notify' then
		if a.event == 'eof' then watch_announce('eof:' .. tostring(watch.seq), t('Host reached end of file')) end
		return
	end
	if watch.hold then return end
	if watch_options.on_mismatch == 'reject' and not watch.match then return end
	watch.applying_remote = true
	if a.type == 'set-paused' then
		mp.set_property_native('pause', a.paused == true)
	elseif a.type == 'set-speed' and a.speed and a.speed > 0 and a.speed <= 16 then
		mp.set_property_native('speed', a.speed)
	elseif a.type == 'seek' and a.pos and a.pos >= 0 then
		local now = mp.get_time()
		if not watch.last_seek_target or math.abs(a.pos - watch.last_seek_target) > 0.5 or now - watch.last_seek_at > 5 then
			watch.last_seek_target = a.pos
			watch.last_seek_at = now
			local dur = mp.get_property_native('duration')
			local target = (dur and dur > 0) and math.min(a.pos, dur) or a.pos
			mp.commandv('seek', tostring(target), 'absolute')
		end
	elseif a.type == 'rate' and a.speed and a.speed > 0 and a.speed <= 16 then
		local restore = mp.get_property_native('speed') or 1
		watch.nudge_token = watch.nudge_token + 1
		local token = watch.nudge_token
		mp.set_property_native('speed', a.speed)
		mp.add_timeout(math.min(5, math.max(1, a.seconds or 3)), function()
			if token == watch.nudge_token and watch.connected and not watch.hold then
				watch.applying_remote = true
				mp.set_property_native('speed', restore)
				watch.applying_remote = false
			end
		end)
	end
	watch.applying_remote = false
end

function watch_handle_response(data, room)
	watch.pending_abort = nil
	if not watch.connected or watch.room ~= room then return end
	if not data or data.ok ~= true then
		local code = data and data.code or 'worker'
		if code == 'not-in-room' and watch_options.reconnect == 'yes' then
			watch_rejoin()
			return
		end
		watch.status = 'error'
		watch_announce('err:' .. code, t('Watch-Together error: ') .. tostring(data and data.error or code))
		watch_refresh_menu()
		return
	end
	watch.seq = data.seq or watch.seq
	watch.role = data.role or watch.role
	watch.status = data.status or 'synced'
	watch.match = data.match ~= false
	watch.parts = data.parts or {}
	watch.media_id = (type(data.media_id) == 'string' and data.media_id ~= '') and data.media_id or nil
	local offer = nil
	local hs = data.host
	if hs and type(hs.stream_url) == 'string' and type(hs.stream_id) == 'string'
		and hs.stream_url:match('^https?://')
		and (hs.stream_id:match('^file:[0-9a-f]+$') or hs.stream_id:match('^url:[0-9a-f]+$')) then
		offer = {url = hs.stream_url, id = hs.stream_id}
	end
	-- Keep a locally published offer until the worker echoes it back: one
	-- failed sync must not silently unpublish the stream (ticks retry).
	if offer then watch.offer = offer end
	-- New or changed offer: the URL often stays identical across re-shares
	-- (same port, same token), so identity — not the URL — decides newness.
	-- Otherwise a re-shared file looks "already adopted" and can never be
	-- accepted again.
	if watch.role == 'client' and offer and (not watch.adopted or watch.adopted.id ~= offer.id) then
		if watch_options.auto_accept_stream == 'yes'
			and mp.get_property_native('path') ~= offer.url then
			watch.adopted = {url = offer.url, id = offer.id}
			watch.offer_seen = offer.id
			watch.hold = false
			watch.last_pos = nil
			mp.commandv('loadfile', offer.url)
			watch_announce(nil, nil)
			mp.commandv('show-text', t('Watch-Together: opened host stream'), 3000)
		elseif watch.offer_seen ~= offer.id then
			watch.offer_seen = offer.id
			mp.commandv('show-text', t('Host is sharing a file — open Watch-Together to accept'), 4000)
		end
	elseif watch.role == 'client' and watch.adopted and not offer
		and hs and hs.media_id and hs.media_id ~= '' then
		-- A live host withdrew the offer: drop the adopted identity so a
		-- later re-share is treated as new instead of already adopted.
		watch.adopted = nil
		watch.offer_seen = nil
		watch_announce('unshared', t('Host stopped sharing — stream ended'))
	end
	if watch.pending_share then watch_complete_share() end
	local relay_err = data.relay_error or ''
	if relay_err ~= '' and relay_err ~= watch.relay_note then
		msg.warn('Watch-Together relay: ' .. relay_err)
	end
	watch.relay_note = relay_err
	if watch.status == 'mismatch' then
		watch_announce('mismatch:' .. tostring(data.host and data.host.media_id),
			t('Media does not match the host — staying unsynchronized'))
	elseif watch.status == 'host-gone' then
		watch_announce('host-gone', t('Host disconnected — waiting for rejoin'))
	elseif watch.status == 'synced' or watch.status == 'hosting' then
		watch.announced = nil
	end
	watch_apply_action(data.action)
	watch_refresh_menu()
end

function watch_sync(reason)
	if not watch.connected or not watch.room or watch.pending_abort then return end
	if reason == 'tick' and watch.hold then return end
	-- Without media this is a presence heartbeat so an empty-handed room
	-- still sees us and picks up the host state when it appears.
	local st = watch_collect()
	local room = watch.room
	local args = watch_base_args('sync', room, st)
	local handle = mp.command_native_async({
		name = 'subprocess', args = args,
		capture_stdout = true, capture_stderr = true, playback_only = false,
	}, function(success, result)
		if not success or not result or result.status ~= 0 then
			watch.pending_abort = nil
			if watch.connected and watch.room == room then
				watch.status = 'error'
				watch_announce('worker-down', t('Watch-Together worker failed — local playback unaffected'))
				watch_refresh_menu()
			end
			return
		end
		watch_handle_response(utils.parse_json(result.stdout or ''), room)
	end)
	watch.pending_abort = function() pcall(function() mp.abort_async_command(handle) end) end
end

function watch_start_timer()
	watch_stop_timer()
	watch.timer = mp.add_periodic_timer(watch_options.report_interval, function() watch_sync('tick') end)
end

function watch_stop_timer()
	if watch.timer then
		watch.timer:kill()
		watch.timer = nil
	end
end

function watch_connect(cmd, room, secret)
	if not watch_worker_available() then
		mp.commandv('show-text', t('Watch-Together worker not found. Build tools/kozu-watch-together.'), 4000)
		return
	end
	-- Media is optional: joining empty-handed is allowed, the room just sees
	-- presence until something is loaded.
	local st = watch_collect()
	if watch.connected then watch_disconnect(true) end
	watch.secret = secret -- memory only; disconnect clears it on leave
	watch.room = room
	watch.connected = true
	watch.role = cmd == 'host' and 'host' or 'client'
	watch.status = 'connecting'
	watch.hold = false
	watch.announced = nil
	watch.relay_note = ''
	local handle = mp.command_native_async({
		name = 'subprocess', args = watch_base_args(cmd, room, st),
		capture_stdout = true, capture_stderr = true, playback_only = false,
	}, function(success, result)
		watch.pending_abort = nil
		if not watch.connected or watch.room ~= room then return end
		if not success or not result or result.status ~= 0 then
			watch.connected = false
			watch.status = 'error'
			mp.commandv('show-text', t('Watch-Together worker failed — local playback unaffected'), 4000)
			watch_refresh_menu()
			return
		end
		local data = utils.parse_json(result.stdout or '')
		if not data or data.ok ~= true then
			watch.connected = false
			watch.status = 'error'
			mp.commandv('show-text', t('Could not join room: ') .. tostring(data and data.error or '?'), 4000)
			watch_refresh_menu()
			return
		end
		watch_announce(nil, nil)
		mp.commandv('show-text', t('Watch-Together: ') .. room .. ' (' .. tostring(data.role) .. ')', 3000)
		watch_handle_response(data, room)
		watch_start_timer()
	end)
	watch.pending_abort = function() pcall(function() mp.abort_async_command(handle) end) end
	watch_refresh_menu()
end

function watch_rejoin()
	if not watch.room then return end
	local cmd = watch.role == 'host' and 'host' or 'join'
	local room = watch.room
	local st = watch_collect()
	local handle = mp.command_native_async({
		name = 'subprocess', args = watch_base_args(cmd, room, st),
		capture_stdout = true, capture_stderr = true, playback_only = false,
	}, function(success, result)
		watch.pending_abort = nil
		if not watch.connected or watch.room ~= room then return end
		if not success or not result or result.status ~= 0 then return end
		watch_handle_response(utils.parse_json(result.stdout or ''), room)
	end)
	watch.pending_abort = function() pcall(function() mp.abort_async_command(handle) end) end
end

function watch_disconnect(silent)
	local room, id = watch.room, watch.id
	if watch.pending_abort then
		watch.pending_abort()
		watch.pending_abort = nil
	end
	watch_stop_timer()
	watch.connected = false
	watch.role = nil
	watch.room = nil
	watch.status = 'idle'
	watch.match = true
	watch.parts = {}
	watch.hold = false
	watch.last_seek_target = nil
	watch.nudge_token = watch.nudge_token + 1
	watch.media_id = nil
	watch.offer = nil
	watch.sharing = false
	watch.adopted = nil
	watch.offer_seen = nil
	watch.pending_share = nil
	watch_stop_serve_process()
	if room then
		local leave_args = {watch_discover_worker(), 'leave', '--room', room, '--id', id}
		watch_add_relay_args(leave_args)
		mp.command_native_async({
			name = 'subprocess',
			args = leave_args,
			capture_stdout = true, capture_stderr = true, playback_only = false,
		}, function() end)
		if not silent then mp.commandv('show-text', t('Watch-Together: left ') .. room, 2500) end
	end
	watch.secret = nil
	watch_refresh_menu()
end

function watch_stream_token(token)
	-- Percent-encode the token for the ?wt= query value; the worker parses
	-- and compares it after decoding, and `wt` is stripped from URL identity.
	return (tostring(token or ''):gsub('[^A-Za-z0-9%-%._~]', function(c)
		return string.format('%%%02X', c:byte())
	end))
end

function watch_build_stream_url(token)
	local bind = watch_options.stream_bind ~= '' and watch_options.stream_bind or '127.0.0.1:8999'
	local host, port = bind:match('^(.-):(%d+)$')
	if not host or not port then return nil end
	local pub = watch_options.stream_advertise ~= '' and watch_options.stream_advertise or host
	pub = pub:match('^(.-):%d+$') or pub
	if pub == '' or pub == '0.0.0.0' or pub == '::' then return nil end
	if pub:find(':') then pub = '[' .. pub .. ']' end
	return 'http://' .. pub .. ':' .. port .. '/file?wt=' .. watch_stream_token(token)
end

function watch_stop_serve_process()
	if watch.serve_abort then
		watch.serve_abort()
		watch.serve_abort = nil
	end
end

function watch_start_serve_file(path, token)
	watch_stop_serve_process()
	local args = {
		watch_discover_worker(), 'serve-file', '--file', path, '--secret', token,
		'--listen', (watch_options.stream_bind ~= '' and watch_options.stream_bind or '127.0.0.1:8999'),
	}
	local handle = mp.command_native_async({
		name = 'subprocess', args = args,
		capture_stdout = true, capture_stderr = true, playback_only = false,
	}, function()
		-- serve-file only exits on failure or when we abort it; the stop
		-- paths clear sharing first, so sharing still set means it died.
		if watch.sharing then
			watch.sharing = false
			watch.offer = nil
			watch.serve_abort = nil
			mp.commandv('show-text', t('Watch-Together: file server stopped — sharing off'), 4000)
			watch_sync('state')
			watch_refresh_menu()
		end
	end)
	watch.serve_abort = function() pcall(function() mp.abort_async_command(handle) end) end
end

function watch_stop_sharing()
	if not watch.sharing then return end
	watch.sharing = false
	watch.offer = nil
	watch_stop_serve_process()
	if watch.connected then watch_sync('state') end
	watch_refresh_menu()
end

-- Second half of Share: runs on the next worker response so the published
-- offer carries the worker-confirmed media id, never a stale guess. Drops
-- the request if the file changed while the sync was in flight.
function watch_complete_share()
	local ps = watch.pending_share
	watch.pending_share = nil
	if watch.role ~= 'host' then return end
	local cur = mp.get_property_native('path')
	if not cur or cur ~= ps.path or not watch.media_id then
		mp.commandv('show-text', t('Watch-Together: media changed, share cancelled'), 3000)
		return
	end
	if ps.link_only then
		watch.offer = {url = ps.path, id = watch.media_id}
		watch.sharing = true
		watch_sync('state')
		mp.commandv('show-text', t('Watch-Together: sharing stream link'), 3000)
		return
	end
	local url = watch_build_stream_url(ps.token)
	if not url then
		mp.commandv('show-text', t('Share needs stream_advertise when bound to all interfaces'), 4000)
		return
	end
	watch.offer = {url = url, id = watch.media_id}
	if watch_options.endpoint ~= '' and (url:find('://127%.') or url:find('://%[::1%]')
		or url:find('://localhost[:/]')) then
		mp.commandv('show-text', t('Sharing a localhost address — remote clients cannot reach it. Set stream_advertise.'), 5000)
	end
	watch_start_serve_file(ps.path, ps.token)
	watch.sharing = true
	watch_sync('state')
	mp.commandv('show-text', t('Watch-Together: streaming file to room'), 3000)
end

function watch_share_click()
	if watch.role ~= 'host' or watch.sharing or watch.pending_share then return end
	local st = watch_collect()
	if not st then
		mp.commandv('show-text', t('Load media first, then share.'), 3000)
		return
	end
	if st.is_url and not st.url:match('^https?://') then
		mp.commandv('show-text', t('Only http(s) links can be shared.'), 3000)
		return
	end
	watch.pending_share = {
		path = st.is_url and st.url or st.path,
		token = watch.secret or watch_new_id(), link_only = st.is_url,
	}
	watch_sync('state')
end

-- Explicit client opt-in: the only place a remote URL is ever opened.
function watch_accept_click()
	if watch.role == 'host' or not watch.offer then return end
	local o = watch.offer
	watch.adopted = {url = o.url, id = o.id}
	watch.offer_seen = o.id
	watch.hold = false
	watch.last_pos = nil
	mp.commandv('loadfile', o.url)
	mp.commandv('show-text', t('Streaming from host — nothing downloaded'), 3000)
end

function watch_status_title()
	if not watch.connected then return t('Status: idle') end
	local s = t('Room ') .. tostring(watch.room) .. ' · ' .. tostring(watch.role)
	if watch.status == 'no-media' then
		s = s .. ' · ' .. t('no media loaded')
	elseif watch.status == 'host-no-media' then
		s = s .. ' · ' .. t('host has no media loaded')
	elseif watch.status == 'mismatch' then
		s = s .. ' · ' .. t('media mismatch, unsynchronized')
	elseif watch.status == 'host-gone' then
		s = s .. ' · ' .. t('host disconnected')
	elseif watch.status == 'error' then
		s = s .. ' · ' .. t('error, local playback unaffected')
	elseif watch.hold then
		s = s .. ' · ' .. t('paused, press Sync now')
	end
	return s
end

function serialize_watch_menu_items()
	local items = {}
	items[#items + 1] = {title = watch_status_title(), selectable = false, muted = true, italic = true}
	if not watch.connected then
		items[#items + 1] = {title = t('Host room'), hint = t('new code'), value = '{host}', keep_open = true}
		items[#items + 1] = {title = t('Join room'), hint = t('enter code'), value = '{join}', keep_open = true}
		items[#items + 1] = {
			title = t('Relay') .. ': ' .. watch_endpoint_label(), selectable = false, muted = true, italic = true,
		}
		if not watch_worker_available() then
			items[#items + 1] = {
				title = t('Worker not found. Build tools/kozu-watch-together.'),
				selectable = false, muted = true, italic = true,
			}
		end
		return items
	end
	for _, p in ipairs(watch.parts) do
		local you = p.id == watch.id:sub(1, 8) and ' (' .. t('you') .. ')' or ''
		items[#items + 1] = {
			title = p.role .. ' · ' .. p.id .. you, selectable = false,
			hint = p.alive and (p.match and t('in sync') or t('other media')) or t('stale'),
		}
	end
	if watch.relay_note ~= '' then
		items[#items + 1] = {
			title = t('Relay issue') .. ': ' .. watch.relay_note,
			selectable = false, muted = true, italic = true,
		}
	end
	if watch.role == 'host' then
		if watch.sharing then
			items[#items + 1] = {title = t('Stop sharing file'), hint = t('streaming'), value = '{unshare}', keep_open = true}
		else
			items[#items + 1] = {title = t('Share this file — stream to room'), hint = t('no download'), value = '{share}', keep_open = true}
		end
	elseif watch.offer then
		local cur = mp.get_property_native('path')
		if watch.adopted and watch.adopted.id == watch.offer.id and cur == watch.offer.url then
			items[#items + 1] = {title = t('Streaming from host'), selectable = false, muted = true, italic = true}
		else
			items[#items + 1] = {title = t("Watch host's stream (no download)"), hint = t('accept'), value = '{accept}', keep_open = true}
			if watch.adopted and not watch.match then
				items[#items + 1] = {title = t('Host stream is not playing — its address may be unreachable from here'), selectable = false, muted = true, italic = true}
			end
		end
	end
	if watch.hold then
		items[#items + 1] = {
			title = t('Media changed — Sync now to resume'), hint = t('waiting'),
			value = '{sync}', keep_open = true,
		}
	else
		items[#items + 1] = {title = t('Sync now'), hint = t('request host state'), value = '{sync}', keep_open = true}
	end
	items[#items + 1] = {title = t('Copy room code'), hint = watch.room, value = '{copy}', keep_open = true}
	items[#items + 1] = {
		title = t('Drift tolerance') .. ': ' .. tostring(watch_options.drift_tolerance) .. 's',
		selectable = false, muted = true, italic = true,
	}
	items[#items + 1] = {title = t('Leave room'), hint = watch.room, value = '{leave}'}
	return items
end

function watch_refresh_menu()
	if watch.menu and watch.menu:is_alive() then watch.menu:update_items(serialize_watch_menu_items()) end
end

function watch_secret_input(cmd, room)
	if Menu:is_open('watch-together-secret') then
		Menu:close()
		return
	end
	Menu:open({
		type = 'watch-together-secret',
		title = t('Relay secret — memory only, never saved'),
		items = {{title = t('Type the relay secret (empty = open relay), then enter.'), selectable = false, muted = true, italic = true}},
		footnote = t('Relay: ') .. watch_endpoint_label(), search_style = 'palette', on_search = 'callback',
		search_debounce = 'submit',
	}, function(event)
		if event.type ~= 'search' then return end
		local secret = trim(event.query or '')
		Menu:close()
		watch_connect(cmd, room, secret ~= '' and secret or nil)
	end)
end

function watch_room_input(cmd)
	if Menu:is_open('watch-together-input') then
		Menu:close()
		return
	end
	local suggestion = cmd == 'host' and (watch_options.room ~= '' and watch_options.room or watch_new_room()) or ''
	local footnote = t('Relay: ') .. watch_endpoint_label()
	Menu:open({
		type = 'watch-together-input',
		title = cmd == 'host' and t('Host room — confirm code') or t('Join room — enter code'),
		items = {{title = t('Type the room code, then enter.'), selectable = false, muted = true, italic = true}},
		footnote = footnote, search_style = 'palette', on_search = 'callback',
		search_debounce = 'submit', search_suggestion = suggestion,
	}, function(event)
		if event.type ~= 'search' then return end
		local code = trim(event.query or '')
		if not watch_valid_room(code) then
			mp.commandv('show-text', t('Room code must be 3-32 chars: letters, digits, dashes.'), 3000)
			return
		end
		Menu:close()
		if watch_options.endpoint ~= '' then
			watch_secret_input(cmd, code)
		else
			watch_connect(cmd, code, nil)
		end
	end)
end

function open_watch_together_menu()
	if Menu:is_open('watch-together') then
		Menu:close()
		return
	end
	watch.menu = Menu:open(
		{type = 'watch-together', title = t('Watch-Together'), items = serialize_watch_menu_items()},
		function(event)
			if event.type == 'close' then
				watch.menu = nil
				return
			end
			if event.type ~= 'activate' then return end
			if event.value == '{host}' then
				watch_room_input('host')
			elseif event.value == '{join}' then
				watch_room_input('join')
			elseif event.value == '{leave}' then
				watch_disconnect(false)
			elseif event.value == '{sync}' then
				watch.hold = false
				watch_sync('manual')
			elseif event.value == '{share}' then
				watch_share_click()
			elseif event.value == '{unshare}' then
				watch_stop_sharing()
			elseif event.value == '{accept}' then
				watch_accept_click()
			elseif event.value == '{copy}' and watch.room then
				set_clipboard(watch.room)
			end
			watch_refresh_menu()
		end)
end

function init_watch_together()
	mp.observe_property('pause', 'bool', function()
		if not watch.connected or watch.applying_remote then return end
		watch_sync('state')
	end)
	mp.observe_property('speed', 'number', function()
		if not watch.connected or watch.applying_remote then return end
		watch_sync('state')
	end)
	mp.observe_property('time-pos', 'number', function(_, pos)
		if not watch.connected or watch.applying_remote or not pos then return end
		if watch.last_pos and math.abs(pos - watch.last_pos) > 2 then
			watch.last_pos = pos
			watch_sync('state')
		else
			watch.last_pos = pos
		end
	end)
	mp.observe_property('path', 'string', function(_, newpath)
		if not watch.connected then return end
		watch.last_pos = nil
		if watch.adopted and newpath ~= watch.adopted.url then watch.adopted = nil end
		if watch.sharing and watch.role == 'host' then
			-- The shared file is gone from the player: stop serving the
			-- stale file rather than streaming something unexpected.
			watch_stop_sharing()
			mp.commandv('show-text', t('Media changed — file sharing stopped'), 3000)
		end
		if watch_options.follow_match ~= 'yes' then watch.hold = true end
		watch.announced = nil
		watch_sync('media')
		watch_refresh_menu()
	end)
	mp.register_event('end-file', function()
		if watch.connected then watch_sync('state') end
	end)
	mp.register_event('shutdown', function()
		if watch.pending_abort then watch.pending_abort() end
		watch_stop_serve_process()
		watch_stop_timer()
		if watch.connected and watch.room then
			local leave_args = {watch_discover_worker(), 'leave', '--room', watch.room, '--id', watch.id}
			watch_add_relay_args(leave_args)
			mp.command_native({
				name = 'subprocess',
				args = leave_args,
				capture_stdout = true, capture_stderr = true, playback_only = false,
			})
		end
	end)
end
