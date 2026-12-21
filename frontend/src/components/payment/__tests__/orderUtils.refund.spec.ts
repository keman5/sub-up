import { describe, expect, it } from 'vitest'
import { canRefund } from '../orderUtils'

describe('refund availability', () => {
  it.each(['COMPLETED', 'REFUND_REQUESTED', 'REFUND_FAILED'])('permits %s', (status) => {
    expect(canRefund(status)).toBe(true)
  })

  it.each(['PARTIALLY_REFUNDED', 'REFUNDING', 'REFUND_PENDING', 'REFUNDED', 'PENDING'])('rejects %s', (status) => {
    expect(canRefund(status)).toBe(false)
  })
})
