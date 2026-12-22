import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import Pagination from '../Pagination.vue'
import en from '@/i18n/locales/en'
import zh from '@/i18n/locales/zh'
import ru from '@/i18n/locales/ru'

describe('Pagination with a lower bound from the server', () => {
  it.each([
    ['zh', '至少 21 条结果', '第 1 页，至少 2 页', '共 21 条结果', '第 1 / 2 页', '下一页'],
    ['en', 'of at least 21 results', 'Page 1 of at least 2', 'of 21 results', 'Page 1 of 2', 'Next'],
    ['ru', 'минимум из 21 результатов', 'Страница 1 минимум из 2', 'из 21 результатов', 'Страница 1 из 2', 'Следующая']
  ])('distinguishes exact and lookahead totals on mobile and desktop (%s)', async (locale, minimum, pages, exact, exactPages, next) => {
    const wrapper = mount(Pagination, {
      props: { page: 1, pageSize: 20, total: 21, totalIsLowerBound: true, showPageSizeSelector: false },
      global: {
        plugins: [createI18n({ legacy: false, locale, messages: { en, zh, ru } })],
        stubs: { Icon: true, Select: true }
      }
    })
    expect(wrapper.text()).toContain(minimum)
    expect(wrapper.text()).toContain(pages)
    await wrapper.get(`button[aria-label="${next}"]`).trigger('click')
    expect(wrapper.emitted('update:page')).toEqual([[2]])

    await wrapper.setProps({ totalIsLowerBound: false })
    expect(wrapper.text()).toContain(exact)
    expect(wrapper.text()).toContain(exactPages)
    expect(wrapper.text()).not.toContain(minimum)
  })
})
