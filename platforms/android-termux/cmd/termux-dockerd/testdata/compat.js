// Uses the REAL dockerode, exactly like Umbrel (packages/umbreld/source): default client, DOCKER_HOST.
const Dockerode = require(process.env.DOCKERODE_PATH)
const docker = new Dockerode()
const out = {}
const code = (e) => (e && e.statusCode) || String(e && e.message)
;(async () => {
	out.ping = String(await docker.ping())
	out.running = (await docker.listContainers()).map((c) => c.Names[0])
	const filtered = await docker.listContainers({
		filters: JSON.stringify({label: ['com.docker.compose.project=app', 'com.docker.compose.service=web']}),
	})
	out.filteredId = filtered[0] && filtered[0].Id
	out.filteredImageId = filtered[0] && filtered[0].ImageID
	const ins = await docker.getContainer(encodeURIComponent('app_web_1')).inspect()
	out.ip = ins.NetworkSettings.Networks.umbrel_main_network.IPAddress
	out.running2 = ins.State.Running
	out.imageId = (await docker.getImage('busybox:1.36').inspect()).Id
	try { await docker.getImage('ghost:1').inspect(); out.missing = 'no error' } catch (e) { out.missing = code(e) }
	const imgs = await docker.listImages({all: true})
	out.images = imgs.map((i) => ({id: i.Id, tags: i.RepoTags}))
	const all = await docker.listContainers({all: true})
	out.containerImageIds = all.map((c) => c.ImageID)
	try { await docker.getImage('getumbrel/web:2').remove({force: false, noprune: true}); out.removeInUse = 'removed' } catch (e) { out.removeInUse = code(e) }
	await docker.getImage('spare:1').remove({force: false, noprune: true})
	try { await docker.getImage('spare:1').inspect(); out.afterRemove = 'still there' } catch (e) { out.afterRemove = code(e) }
	// the exact pull pattern from docker-pull.ts, image already present
	out.pullPresent = await new Promise((resolve, reject) => {
		docker.pull('busybox:1.36', (err, stream) => {
			if (err) return reject(err)
			let layers = 0
			docker.modem.followProgress(stream, (e) => (e ? reject(e) : resolve({layers})), (ev) => { if (ev.status === 'Pulling fs layer') layers++ })
		})
	})
	// pull that fails: followProgress must reject
	out.pullFail = await new Promise((resolve) => {
		docker.pull('ghost.invalid/x:1', (err, stream) => {
			if (err) return resolve('pull error: ' + code(err))
			docker.modem.followProgress(stream, (e) => resolve(e ? 'rejected' : 'resolved?!'), () => {})
		})
	})
	console.log(JSON.stringify(out))
})().catch((e) => { console.error('COMPAT FAILURE', e); process.exit(1) })
