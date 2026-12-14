import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { maxAttachmentSize, receiveAttachment, startSendingAttachment } from '../attachmentTransfer'

class FakeChannel {
  bufferedAmount = 0
  onopen: (() => Promise<void> | void) | null = null
  onmessage: ((event: { data: unknown }) => Promise<void> | void) | null = null
  send = vi.fn()
  close = vi.fn()
}

class FakePeer {
  static instances: FakePeer[] = []
  onicecandidate: ((event: { candidate: unknown }) => void) | null = null
  ondatachannel: ((event: { channel: FakeChannel }) => void) | null = null
  channel = new FakeChannel()
  createDataChannel = vi.fn(() => this.channel)
  createOffer = vi.fn(async () => ({ type: 'offer', sdp: 'fake-offer' }))
  createAnswer = vi.fn(async () => ({ type: 'answer', sdp: 'fake-answer' }))
  iceGatheringState = 'complete'
  getStats = vi.fn(async () => new Map<string, { type: string }>())
  setLocalDescription = vi.fn(async () => undefined)
  setRemoteDescription = vi.fn(async () => undefined)
  addIceCandidate = vi.fn(async () => undefined)
  close = vi.fn()

  constructor() {
    FakePeer.instances.push(this)
  }
}

class FakeSocket {
  static instances: FakeSocket[] = []
  onmessage: ((event: { data: string }) => Promise<void> | void) | null = null
  onerror: (() => void) | null = null
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  send = vi.fn()
  close = vi.fn()

  constructor() {
    FakeSocket.instances.push(this)
  }
}

describe('attachment transfer', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    FakePeer.instances = []
    FakeSocket.instances = []
    vi.stubGlobal('WebSocket', FakeSocket)
    vi.stubGlobal('RTCPeerConnection', FakePeer)
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('limits attachments to 10 MB', () => {
    expect(maxAttachmentSize).toBe(10 * 1024 * 1024)
  })

  it('sends extraction credentials in the first signaling frame, not the URL', () => {
    startSendingAttachment(new File([], 'report.txt'), { key: 'key', password: 'pass' }, {})
    const sender = FakeSocket.instances[0]
    sender.onopen?.()
    expect(sender.send).toHaveBeenCalledWith(JSON.stringify({ type: 'auth', key: 'key', password: 'pass', role: 'sender' }))

    receiveAttachment({ key: 'key', password: 'pass' }, {})
    const receiver = FakeSocket.instances[1]
    receiver.onopen?.()
    expect(receiver.send).toHaveBeenCalledWith(JSON.stringify({ type: 'auth', key: 'key', password: 'pass', role: 'receiver' }))
    expect(receiver.send).toHaveBeenCalledWith('{"type":"ready"}')
  })

  it('reports a sender signaling disconnect instead of silently waiting', () => {
    const onError = vi.fn()
    startSendingAttachment(new File([], 'report.txt'), { key: 'key', password: 'pass' }, { onError })
    FakeSocket.instances[0].onclose?.()
    expect(onError).toHaveBeenCalledWith('信令连接已断开，请重新创建分享并保持发送页面打开')
  })

  it('reports receiver signaling disconnect immediately and clears its timeout', async () => {
    const onError = vi.fn()
    receiveAttachment({ key: 'key', password: 'pass' }, { onError })
    FakeSocket.instances[0].onclose?.()
    expect(onError).toHaveBeenCalledWith('信令连接已断开，请重新尝试连接')
    await vi.advanceTimersByTimeAsync(30_000)
    expect(onError).toHaveBeenCalledTimes(1)
  })

  it('identifies unresolved local-network candidates after the sender has answered', async () => {
    vi.stubGlobal('navigator', { userAgent: 'Mozilla/5.0 (Macintosh)' })
    const onError = vi.fn()
    const onStatus = vi.fn()
    const stop = receiveAttachment({ key: 'key', password: 'pass' }, { onError, onStatus })
    const socket = FakeSocket.instances[0]
    const peer = FakePeer.instances[0]
    peer.onicecandidate?.({ candidate: { candidate: 'candidate:1 1 udp 1 local-host.local 12345 typ host', address: 'local-host.local' } })
    await socket.onmessage?.({ data: JSON.stringify({ type: 'offer', payload: { type: 'offer', sdp: 'test' } }) })
    await socket.onmessage?.({ data: JSON.stringify({ type: 'candidate', payload: { candidate: 'candidate:2 1 udp 1 remote-host.local 12346 typ host' } }) })

    expect(onStatus).toHaveBeenCalledWith('已联系到发送方，正在建立 WebRTC 点对点连接…')
    await vi.advanceTimersByTimeAsync(30_000)
    expect(onError).toHaveBeenCalledWith('WebRTC 本地网络连接失败。请检查 macOS「系统设置 → 隐私与安全 → 本地网络」中的 Chrome 权限，然后重新连接。')
    expect(peer.close).toHaveBeenCalled()
    stop()
  })

  it('keeps the sender available until receipt is acknowledged and supports a receiver retry', async () => {
    const onError = vi.fn()
    const stop = startSendingAttachment(new File([], 'report.txt'), { key: 'key', password: 'pass' }, { onError })
    const socket = FakeSocket.instances[0]

    await socket.onmessage?.({ data: JSON.stringify({ type: 'ready' }) })
    expect(FakePeer.instances).toHaveLength(1)
    expect(FakePeer.instances[0].createOffer).toHaveBeenCalledOnce()

    await vi.advanceTimersByTimeAsync(60_000)
    expect(socket.close).not.toHaveBeenCalled()
    expect(onError).not.toHaveBeenCalled()

    await socket.onmessage?.({ data: JSON.stringify({ type: 'ready' }) })
    expect(FakePeer.instances).toHaveLength(2)
    expect(FakePeer.instances[0].close).toHaveBeenCalledOnce()
    expect(FakePeer.instances[1].createOffer).toHaveBeenCalledOnce()

    await FakePeer.instances[1].channel.onopen?.()
    await socket.onmessage?.({ data: JSON.stringify({ type: 'ready' }) })
    expect(FakePeer.instances).toHaveLength(3)

    await FakePeer.instances[2].channel.onmessage?.({ data: JSON.stringify({ kind: 'received' }) })
    expect(socket.close).toHaveBeenCalledOnce()
    await socket.onmessage?.({ data: JSON.stringify({ type: 'ready' }) })
    expect(FakePeer.instances).toHaveLength(3)

    stop()
  })

  it('verifies expected attachment metadata and rejects chunk overflow or premature binary data', () => {
    const expected = { name: 'report.pdf', size: 5, type: 'application/pdf' }

    // 1. Premature binary chunk before metadata must abort immediately.
    const prematureErr = vi.fn()
    receiveAttachment({ key: 'k', password: 'p' }, { onError: prematureErr }, expected)
    const ch1 = new FakeChannel()
    FakePeer.instances[0].ondatachannel?.({ channel: ch1 })
    ch1.onmessage?.({ data: new Blob(['abc']) })
    expect(prematureErr).toHaveBeenCalledWith('未收到附件元数据，已中止接收')

    // 2. Spoofed filename/size mismatching server-authenticated metadata must be rejected.
    const spoofErr = vi.fn()
    receiveAttachment({ key: 'k', password: 'p' }, { onError: spoofErr }, expected)
    const ch2 = new FakeChannel()
    FakePeer.instances[1].ondatachannel?.({ channel: ch2 })
    ch2.onmessage?.({ data: JSON.stringify({ kind: 'metadata', name: 'evil.exe', size: 5, type: 'application/x-msdownload' }) })
    expect(spoofErr).toHaveBeenCalledWith('附件信息与分享记录不一致，已拒绝接收')

    // 3. Binary chunks exceeding declared metadata.size must abort before buffering unboundedly.
    const overflowErr = vi.fn()
    receiveAttachment({ key: 'k', password: 'p' }, { onError: overflowErr }, expected)
    const ch3 = new FakeChannel()
    FakePeer.instances[2].ondatachannel?.({ channel: ch3 })
    ch3.onmessage?.({ data: JSON.stringify({ kind: 'metadata', ...expected }) })
    ch3.onmessage?.({ data: new Blob(['123456']) })
    expect(overflowErr).toHaveBeenCalledWith('附件大小超出声明范围，已中止接收')

    // 4. Valid transfer matching expected metadata completes cleanly.
    const onComplete = vi.fn()
    receiveAttachment({ key: 'k', password: 'p' }, { onComplete }, expected)
    const ch4 = new FakeChannel()
    FakePeer.instances[3].ondatachannel?.({ channel: ch4 })
    ch4.onmessage?.({ data: JSON.stringify({ kind: 'metadata', ...expected }) })
    ch4.onmessage?.({ data: new Blob(['12']) })
    ch4.onmessage?.({ data: new Blob(['345']) })
    ch4.onmessage?.({ data: JSON.stringify({ kind: 'complete' }) })
    expect(onComplete).toHaveBeenCalledOnce()
    expect(onComplete.mock.calls[0][0].name).toBe('report.pdf')
    expect(onComplete.mock.calls[0][0].size).toBe(5)
  })
})
