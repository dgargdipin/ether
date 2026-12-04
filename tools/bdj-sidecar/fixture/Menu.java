// SPDX-License-Identifier: CC0-1.0
import java.awt.Color;
import java.awt.Component;
import java.awt.Font;
import java.awt.Graphics;
import java.awt.event.MouseAdapter;
import java.awt.event.MouseEvent;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.Socket;
import javax.tv.xlet.Xlet;
import javax.tv.xlet.XletContext;
import org.dvb.event.EventManager;
import org.dvb.event.UserEvent;
import org.dvb.event.UserEventListener;
import org.dvb.event.UserEventRepository;
import org.havi.ui.HScene;
import org.havi.ui.HSceneFactory;

public class Menu implements Xlet, UserEventListener {
    private HScene scene;
    private Card card;
    private volatile Color color = Color.BLUE;
    private volatile String caption = "Ether BD-J fixture";

    public void initXlet(XletContext context) {
        scene = HSceneFactory.getInstance().getDefaultHScene();
        card = new Card();
        card.setBounds(0, 0, 1920, 1080);
        card.addMouseListener(new MouseAdapter() {
            public void mousePressed(MouseEvent event) {
                color = Color.RED;
                caption = "Pointer received";
                card.repaint();
            }
        });
        scene.add(card);
        UserEventRepository keys = new UserEventRepository("Fixture");
        keys.addAllArrowKeys();
        EventManager.getInstance().addUserEventListener(this, keys);
    }

    public void startXlet() {
        try (Socket socket = new Socket()) {
            socket.connect(new InetSocketAddress("127.0.0.1", 9), 100);
            color = Color.MAGENTA;
        } catch (SecurityException expected) {
            // The Xlet policy denies connecting even to loopback.
        } catch (IOException e) {
            color = Color.MAGENTA; // The Java policy should deny before socket IO.
        }
        scene.setVisible(true);
        card.requestFocus();
        card.repaint();
    }

    public void userEventReceived(UserEvent event) {
        color = Color.GREEN;
        caption = "Key received";
        card.repaint();
    }

    public void pauseXlet() { scene.setVisible(false); }

    public void destroyXlet(boolean unconditional) {
        EventManager.getInstance().removeUserEventListener(this);
        HSceneFactory.getInstance().dispose(scene);
    }

    private class Card extends Component {
        public void paint(Graphics g) {
            // Optional disc artwork can be absent when a menu is painted.
            g.drawImage(null, 0, 0, 32, 32, 0, 0, 32, 32, this);
            g.setColor(color);
            g.fillRect(0, 0, 512, 160);
            g.setColor(Color.WHITE);
            g.setFont(new Font("Dialog", Font.BOLD, 36));
            g.drawString(caption, 22, 80);
        }
    }
}
