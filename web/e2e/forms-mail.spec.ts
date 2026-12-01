import { expect, test } from '@playwright/test'
import { once } from 'node:events'
import { createServer } from 'node:net'
import type { AddressInfo } from 'node:net'

test.use({ baseURL: process.env.E2E_BASE_URL })

const smtp = createServer(socket => {
  socket.write('220 test ESMTP\r\n')
  socket.once('data', () => socket.end('250 test\r\n'))
})

test.beforeAll(async () => {
  const listening = once(smtp, 'listening')
  smtp.listen(0, '127.0.0.1')
  await listening
})

test.afterAll(async () => {
  const closed = once(smtp, 'close')
  smtp.close()
  await closed
})

test('owner saves mail settings and edits the template without re-entering the password', async ({ page }) => {
  await page.goto('/login')
  await page.getByLabel('Логин').fill('admin')
  await page.getByLabel('Пароль').fill('e2e-test-password')
  await page.getByRole('button', { name: 'Войти' }).click()
  await page.getByRole('button', { name: 'Почта для форм' }).click()

  const dialog = page.getByRole('dialog', { name: 'Почта для форм' })
  await expect(dialog.getByLabel('SMTP-хост')).toBeVisible()
  await dialog.getByLabel('Включить отправку').uncheck()
  const check = dialog.getByRole('button', { name: 'Проверить SMTP' })
  await expect(check).toBeDisabled()
  await dialog.getByLabel('SMTP-хост').fill('127.0.0.1')
  await dialog.getByLabel('Порт').fill(String((smtp.address() as AddressInfo).port))
  await dialog.getByLabel('Ящик отправителя').fill('forms@example.test')
  await dialog.getByLabel('Пароль приложения').fill('browser-test-app-password')
  await dialog.getByLabel('Тема письма').fill('Заявка: {{form_title}}')
  await dialog.getByRole('button', { name: 'Сохранить' }).click()
  await expect(dialog.getByText('Настройки почты сохранены')).toBeVisible()
  await expect(dialog.getByLabel('Пароль приложения')).toHaveValue('')

  await page.reload()
  await page.getByRole('button', { name: 'Почта для форм' }).click()
  await expect(dialog.getByLabel('SMTP-хост')).toHaveValue('127.0.0.1')
  await expect(dialog.getByLabel('Тема письма')).toHaveValue('Заявка: {{form_title}}')
  await expect(dialog.getByLabel('Пароль приложения')).toHaveValue('')
  await expect(dialog.getByText('Пароль сохранён; оставьте поле пустым, чтобы сохранить его.', { exact: false })).toBeVisible()
  await expect(dialog.getByLabel('Включить отправку')).not.toBeChecked()
  await check.click()
  await expect(dialog.getByRole('alert')).toContainText('Не удалось установить STARTTLS')
  await dialog.getByLabel('Тема письма').fill('Обновлено: {{form_title}}')
  await dialog.getByRole('button', { name: 'Сохранить' }).click()
  await expect(dialog.getByText('Настройки почты сохранены')).toBeVisible()
  await dialog.getByRole('button', { name: 'Шаблон по умолчанию' }).click()
  await expect(dialog.getByLabel('Тема письма')).toHaveValue('Новая заявка — {{form_title}}')
  await dialog.getByRole('button', { name: 'Закрыть', exact: true }).click()
  await page.getByRole('button', { name: 'Почта для форм' }).click()
  await expect(dialog.getByLabel('Тема письма')).toHaveValue('Обновлено: {{form_title}}')
})
